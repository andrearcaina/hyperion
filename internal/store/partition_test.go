package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/andrearcaina/hyperion/internal/logger"
	"github.com/hashicorp/raft"
)

func TestLeaderPartitionAndLocalRecovery(t *testing.T) {
	type replica struct {
		store     *Store
		transport *raft.InmemTransport
	}

	nodes := make([]replica, 0, 3)
	log := logger.New(nil)
	for _, id := range []string{"n1", "n2", "n3"} {
		address := id + ":9001"
		database := openTestDB(t, id)
		fsm, err := NewFSM(database)
		if err != nil {
			t.Fatal(err)
		}
		_, transport := raft.NewInmemTransport(raft.ServerAddress(address))
		t.Cleanup(func() { _ = transport.Close() })

		config := raft.DefaultConfig()
		config.LocalID = raft.ServerID(id)
		config.HeartbeatTimeout = 150 * time.Millisecond
		config.ElectionTimeout = 150 * time.Millisecond
		config.LeaderLeaseTimeout = 100 * time.Millisecond
		logs := raft.NewInmemStore()
		consensus, err := raft.NewRaft(config, fsm, logs, logs, raft.NewInmemSnapshotStore(), transport)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := consensus.Shutdown().Error(); err != nil {
				t.Error(err)
			}
		})

		store := &Store{db: database, logger: log, node: &Node{
			raft: consensus, logger: log,
			cfg: NodeConfig{
				NodeID: id, NodeAddr: address, ApplyTimeout: 3 * time.Second,
				HTTPAddress: id + ":8080", GRPCAddress: id + ":8081",
			},
		}}
		for _, peer := range nodes {
			peer.transport.Connect(transport.LocalAddr(), transport)
			transport.Connect(peer.transport.LocalAddr(), peer.transport)
		}
		nodes = append(nodes, replica{store: store, transport: transport})
	}

	// Bootstrap only n1 so the test starts with a known leader.
	oldLeader := nodes[0]
	if err := oldLeader.store.BootstrapCluster(); err != nil {
		t.Fatal(err)
	}
	majority := nodes[1:]
	for _, peer := range majority {
		id := peer.store.node.cfg.NodeID
		if err := oldLeader.store.Join(id, string(peer.transport.LocalAddr()), id+":8080", id+":8081"); err != nil {
			t.Fatal(err)
		}
	}

	const key = "partition-test"
	const minorityKey = "minority-write"
	const before = "before-partition"
	const after = "written-by-new-leader"
	if err := oldLeader.store.Set(key, []byte(before)); err != nil {
		t.Fatal(err)
	}
	if !oldLeader.store.IsLeader() {
		t.Fatal("n1 lost leadership before the partition")
	}

	oldLeader.transport.DisconnectAll()
	for _, peer := range majority {
		peer.transport.Disconnect(oldLeader.transport.LocalAddr())
	}

	var newLeader *Store
	waitForPartitionCondition(t, "remaining replicas to elect a new leader", func() bool {
		for _, peer := range majority {
			if peer.store.IsLeader() {
				newLeader = peer.store
				return true
			}
		}
		return false
	})
	if err := oldLeader.store.Set(minorityKey, []byte("should-not-commit")); err == nil {
		t.Fatal("isolated former leader acknowledged a write")
	}
	if err := newLeader.Set(key, []byte(after)); err != nil {
		t.Fatalf("write on the new leader: %v", err)
	}
	if value, err := oldLeader.store.db.Get([]byte(key)); err != nil || string(value) != before {
		t.Fatalf("isolated leader's local value = %q, %v; want %q", value, err, before)
	}

	for _, peer := range majority {
		peer.transport.Connect(oldLeader.transport.LocalAddr(), oldLeader.transport)
		oldLeader.transport.Connect(peer.transport.LocalAddr(), peer.transport)
	}
	for _, peer := range nodes {
		waitForPartitionCondition(t, peer.store.node.cfg.NodeID+" to apply the majority write locally", func() bool {
			// The API can forward reads to the leader. Reading Badger
			// directly proves this particular replica applied the write.
			value, err := peer.store.db.Get([]byte(key))
			return err == nil && string(value) == after
		})
		if _, err := peer.store.db.Get([]byte(minorityKey)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: minority write should be absent, got %v", peer.store.node.cfg.NodeID, err)
		}
	}
}

func waitForPartitionCondition(t *testing.T, description string, condition func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for !condition() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", description)
		case <-ticker.C:
		}
	}
}

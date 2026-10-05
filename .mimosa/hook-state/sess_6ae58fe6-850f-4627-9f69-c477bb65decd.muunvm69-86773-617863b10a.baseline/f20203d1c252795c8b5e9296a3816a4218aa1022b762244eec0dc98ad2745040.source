package api

import (
	"testing"

	"github.com/wait/wait/utils/streamlimit"
)

func TestWSAdmissionQuotaEnforcesPerIPAndReturnsSlots(t *testing.T) {
	quota := streamlimit.New(streamlimit.Limits{
		MaxConnectionsGlobal: 3,
		MaxConnectionsPerKey: 2,
	})
	lease1, ok := quota.Acquire("192.0.2.1")
	if !ok {
		t.Fatal("first connection was rejected")
	}
	lease2, ok := quota.Acquire("192.0.2.1")
	if !ok {
		t.Fatal("second connection was rejected")
	}
	if _, ok := quota.Acquire("192.0.2.1"); ok {
		t.Fatal("third connection from the same IP was admitted")
	}

	lease3, ok := quota.Acquire("192.0.2.2")
	if !ok {
		t.Fatal("connection from another IP was rejected before global capacity")
	}
	if _, ok := quota.Acquire("192.0.2.3"); ok {
		t.Fatal("connection above global capacity was admitted")
	}

	lease1.Release()
	lease1.Release()
	if lease4, ok := quota.Acquire("192.0.2.1"); !ok {
		t.Fatal("released slot was not returned")
	} else {
		lease4.Release()
	}
	lease2.Release()
	lease3.Release()
}

func TestParsePublicClientsWSRequestClassifiesSnapshotCost(t *testing.T) {
	tests := []struct {
		message string
		uuid    string
		cost    int64
		ok      bool
	}{
		{message: "get", cost: 10, ok: true},
		{message: "get node-1", uuid: "node-1", cost: 1, ok: true},
		{message: "get   node-2  ", uuid: "node-2", cost: 1, ok: true},
		{message: "get ", ok: false},
		{message: "unknown", ok: false},
	}

	for _, test := range tests {
		uuid, cost, ok := parsePublicClientsWSRequest(test.message)
		if uuid != test.uuid || cost != test.cost || ok != test.ok {
			t.Errorf("parsePublicClientsWSRequest(%q) = (%q, %d, %t), want (%q, %d, %t)", test.message, uuid, cost, ok, test.uuid, test.cost, test.ok)
		}
	}
}

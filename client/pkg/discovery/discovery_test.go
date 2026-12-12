package discovery

import (
	"net"
	"testing"
	"time"
)

func TestGetActiveDonorsRequiresPairedAndActive(t *testing.T) {
	pool := NewPool([]byte("test-key"))
	pool.donors["unpaired"] = &DonorNode{
		ID:       "unpaired",
		IP:       net.ParseIP("192.168.1.9"),
		State:    "ACTIVE",
		Paired:   false,
		Carrier:  "Airtel",
		Tech:     "5G",
		LastSeen: time.Now(),
	}
	pool.donors["stopped"] = &DonorNode{
		ID:       "stopped",
		IP:       net.ParseIP("192.168.1.10"),
		State:    "STOPPED",
		Paired:   true,
		Carrier:  "Jio",
		Tech:     "5G",
		LastSeen: time.Now(),
	}
	pool.donors["active_paired"] = &DonorNode{
		ID:       "active_paired",
		IP:       net.ParseIP("192.168.1.11"),
		State:    "ACTIVE",
		Paired:   true,
		Carrier:  "Airtel",
		Tech:     "5G",
		LastSeen: time.Now(),
	}

	active := pool.GetActiveDonors()
	if len(active) != 1 || active[0].ID != "active_paired" {
		t.Fatalf("expected only active_paired in GetActiveDonors, got %+v", active)
	}
	if active[0].Carrier != "Airtel" || active[0].Tech != "5G" {
		t.Fatalf("expected Airtel 5G metadata, got %s %s", active[0].Carrier, active[0].Tech)
	}

	all := pool.GetAllDonors()
	if len(all) != 3 {
		t.Fatalf("expected 3 nodes in GetAllDonors, got %d", len(all))
	}
}

func TestGetActiveDonorsSortedDeterministically(t *testing.T) {
	pool := NewPool([]byte("test-key"))
	for _, id := range []string{"donor_zeta", "donor_alpha", "donor_mid", "donor_beta"} {
		pool.donors[id] = &DonorNode{
			ID:       id,
			IP:       net.ParseIP("192.168.1.9"),
			State:    "ACTIVE",
			Paired:   true,
			LastSeen: time.Now(),
		}
	}

	want := []string{"donor_alpha", "donor_beta", "donor_mid", "donor_zeta"}
	for run := 0; run < 50; run++ {
		active := pool.GetActiveDonors()
		if len(active) != len(want) {
			t.Fatalf("expected %d donors, got %d", len(want), len(active))
		}
		for i, id := range want {
			if active[i].ID != id {
				t.Fatalf("run %d index %d: want %s, got %s", run, i, id, active[i].ID)
			}
		}
	}
}

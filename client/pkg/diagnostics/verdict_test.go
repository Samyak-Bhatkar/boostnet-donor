package diagnostics

import (
	"strings"
	"testing"
	"time"
)

func TestVerdictPairingAndLinkStates(t *testing.T) {
	engine := NewVerdictEngine()

	unpaired := engine.Evaluate(&NodeMetrics{
		NodeID: "d1",
		IP:     "192.168.1.9",
		Paired: false,
	})
	if unpaired.Verdict != "NOT_PAIRED" {
		t.Fatalf("expected NOT_PAIRED, got %s", unpaired.Verdict)
	}

	authBad := engine.Evaluate(&NodeMetrics{
		NodeID:     "d1",
		IP:         "192.168.1.9",
		CtrlPort:   9998,
		Paired:     true,
		AuthFailed: true,
	})
	if authBad.Verdict != "PAIRING_AUTH_MISMATCH" {
		t.Fatalf("expected PAIRING_AUTH_MISMATCH, got %s", authBad.Verdict)
	}

	lostZeroTime := engine.Evaluate(&NodeMetrics{
		NodeID:            "d1",
		IP:                "192.168.1.9",
		CtrlPort:          9998,
		Paired:            true,
		ConsecutiveLosses: 3,
	})
	if lostZeroTime.Verdict != "LINK_LOST_OR_APP_KILLED" {
		t.Fatalf("expected LINK_LOST_OR_APP_KILLED, got %s", lostZeroTime.Verdict)
	}
	for _, ev := range lostZeroTime.Evidence {
		if strings.Contains(ev, "922337") {
			t.Fatalf("unexpected zero-time overflow in evidence: %s", ev)
		}
	}

	healthy := engine.Evaluate(&NodeMetrics{
		NodeID:          "d1",
		IP:              "192.168.1.9",
		Paired:          true,
		LocalRTTMs:      12.4,
		PacketLossPct:   0,
		LastPingSuccess: time.Now(),
	})
	if healthy.Verdict != "OK" {
		t.Fatalf("expected OK, got %s", healthy.Verdict)
	}
}

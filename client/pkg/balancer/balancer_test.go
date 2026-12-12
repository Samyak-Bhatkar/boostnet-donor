package balancer

import (
	"net"
	"testing"

	"boostnet-client/pkg/discovery"
)

type staticPool struct {
	donors []*discovery.DonorNode
}

func (p *staticPool) GetActiveDonors() []*discovery.DonorNode {
	return p.donors
}

func makeDonors(ids ...string) []*discovery.DonorNode {
	out := make([]*discovery.DonorNode, 0, len(ids))
	for i, id := range ids {
		out = append(out, &discovery.DonorNode{
			ID:     id,
			IP:     net.IPv4(192, 168, 1, byte(10+i)),
			State:  "ACTIVE",
			Paired: true,
		})
	}
	return out
}

func TestYouTubeFamilyPinsToSameDonor(t *testing.T) {
	pool := &staticPool{
		donors: makeDonors("donor_airtel", "donor_jio", "donor_vi"),
	}
	bal := New(pool)

	ytHosts := []string{
		"www.youtube.com:443",
		"m.youtube.com:443",
		"rr3---sn-gwpa-qxa6.googlevideo.com:443",
		"rr1---sn-ci5gup-cvhl.googlevideo.com:443",
		"i.ytimg.com:443",
		"youtu.be:443",
		"yt3.ggpht.com:443",
		"youtubei.googleapis.com:443",
	}

	first, err := bal.PickDonor(ytHosts[0])
	if err != nil {
		t.Fatalf("PickDonor failed: %v", err)
	}
	for _, host := range ytHosts[1:] {
		picked, err := bal.PickDonor(host)
		if err != nil {
			t.Fatalf("PickDonor(%s) failed: %v", host, err)
		}
		if picked.ID != first.ID {
			t.Fatalf("host %s mapped to %s, expected same YouTube family donor %s", host, picked.ID, first.ID)
		}
	}
}

func TestNonYouTubeGoogleHostsStayIndependent(t *testing.T) {
	if routingKey("www.google.com:443") == routingKey("www.youtube.com:443") {
		t.Fatal("expected www.google.com not to share the YouTube routing key")
	}
	if routingKey("drive.google.com:443") == routingKey("www.youtube.com:443") {
		t.Fatal("expected drive.google.com not to share the YouTube routing key")
	}
}

func TestRendezvousMinimalDisruptionOnDonorDrop(t *testing.T) {
	donorsAll := makeDonors("donor_1", "donor_2", "donor_3")
	pool := &staticPool{donors: donorsAll}
	bal := New(pool)

	domains := []string{
		"youtube.com:443", "github.com:443", "cloudflare.com:443",
		"example.org:443", "wikipedia.org:443", "reddit.com:443",
		"stackoverflow.com:443", "npmjs.org:443", "golang.org:443",
		"mozilla.org:443", "python.org:443", "kernel.org:443",
	}

	before := make(map[string]string, len(domains))
	for _, d := range domains {
		picked, err := bal.PickDonor(d)
		if err != nil {
			t.Fatalf("PickDonor(%s) failed: %v", d, err)
		}
		before[d] = picked.ID
	}

	// Drop donor_2; domains previously on donor_1 or donor_3 must not move.
	pool.donors = makeDonors("donor_1", "donor_3")
	for _, d := range domains {
		after, err := bal.PickDonor(d)
		if err != nil {
			t.Fatalf("PickDonor(%s) after drop failed: %v", d, err)
		}
		if before[d] != "donor_2" && after.ID != before[d] {
			t.Fatalf("domain %s remapped from %s to %s even though %s stayed active", d, before[d], after.ID, before[d])
		}
	}
}

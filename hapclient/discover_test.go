package hapclient

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/brutella/dnssd"
)

// newTestBrowser returns a Browser without the mDNS goroutine, so tests can
// feed it entries directly.
func newTestBrowser() *Browser {
	return &Browser{addrs: map[string]string{}, wake: make(chan struct{})}
}

func entry(id string, ip string, port int) dnssd.BrowseEntry {
	return dnssd.BrowseEntry{IPs: []net.IP{net.ParseIP(ip)}, Port: port, Text: map[string]string{"id": id}}
}

func TestBrowserLookupWaitsForAnnouncement(t *testing.T) {
	b := newTestBrowser()
	go func() {
		time.Sleep(20 * time.Millisecond)
		b.add(entry("aa:bb:cc:dd:ee:ff", "fe80::1", 1)) // IPv6 only: ignored
		b.add(entry("11:22:33:44:55:66", "192.168.1.9", 7000))
		b.add(entry("aa:bb:cc:dd:ee:ff", "192.168.1.5", 49152))
	}()
	addr, err := b.Lookup(context.Background(), "AA:BB:CC:DD:EE:FF", time.Second)
	if err != nil || addr != "192.168.1.5:49152" {
		t.Fatalf("Lookup = %q, %v", addr, err)
	}
}

func TestBrowserFollowsPortChange(t *testing.T) {
	b := newTestBrowser()
	b.add(entry("AA:BB", "192.168.1.5", 1000))
	b.remove(entry("AA:BB", "192.168.1.5", 1000))
	if _, err := b.Lookup(context.Background(), "aa:bb", 10*time.Millisecond); err == nil {
		t.Fatal("removed accessory still found")
	}
	b.add(entry("AA:BB", "192.168.1.5", 2000))
	if addr, err := b.Lookup(context.Background(), "aa:bb", time.Second); err != nil || addr != "192.168.1.5:2000" {
		t.Fatalf("Lookup = %q, %v", addr, err)
	}
}

func TestBrowserLookupTimeoutAndCancel(t *testing.T) {
	b := newTestBrowser()
	if _, err := b.Lookup(context.Background(), "x", 10*time.Millisecond); err == nil {
		t.Fatal("expected timeout")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Lookup(ctx, "x", time.Second); err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

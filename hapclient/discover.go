package hapclient

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/brutella/dnssd"
)

// Browser keeps a single mDNS browse for _hap._tcp running and remembers the
// latest address (host:port) of every accessory by its pairing ID (the "id"
// TXT record). Accessories such as the HomePod pick a new port after a
// restart; the browser sees their announcements, so Lookup stays current.
//
// Use one long-lived Browser rather than a fresh browse per lookup:
// brutella/dnssd leaves goroutines behind when a browse ends, and its socket
// readers spin on the closed socket if the context ends by deadline rather
// than cancellation. Repeated short browses therefore leak memory and CPU.
type Browser struct {
	mu    sync.Mutex
	addrs map[string]string // upper-case pairing ID -> host:port
	wake  chan struct{}     // closed and replaced on every change
}

// NewBrowser starts browsing until ctx ends.
func NewBrowser(ctx context.Context) *Browser {
	b := &Browser{addrs: map[string]string{}, wake: make(chan struct{})}
	go b.run(ctx)
	return b
}

func (b *Browser) run(parent context.Context) {
	// dnssd's readers only stop on context.Canceled, so never hand it a
	// context that can end with DeadlineExceeded.
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	defer cancel()
	defer context.AfterFunc(parent, cancel)()
	for {
		// LookupType blocks until ctx is cancelled; it returns early only
		// if the multicast socket cannot be opened.
		_ = dnssd.LookupType(ctx, "_hap._tcp.local.", b.add, b.remove)
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func (b *Browser) add(e dnssd.BrowseEntry) {
	id := strings.ToUpper(e.Text["id"])
	if id == "" || e.Port == 0 {
		return
	}
	for _, ip := range e.IPs {
		if ip.To4() != nil {
			b.set(id, net.JoinHostPort(ip.String(), strconv.Itoa(e.Port)))
			return
		}
	}
}

func (b *Browser) remove(e dnssd.BrowseEntry) {
	if id := strings.ToUpper(e.Text["id"]); id != "" {
		b.set(id, "")
	}
}

func (b *Browser) set(id, addr string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if addr == "" {
		delete(b.addrs, id)
	} else {
		b.addrs[id] = addr
	}
	close(b.wake)
	b.wake = make(chan struct{})
}

// Lookup returns the current address of the accessory with the given pairing
// ID, waiting up to timeout for it to be announced.
func (b *Browser) Lookup(ctx context.Context, id string, timeout time.Duration) (string, error) {
	id = strings.ToUpper(id)
	t := time.NewTimer(timeout)
	defer t.Stop()
	for {
		b.mu.Lock()
		addr, wake := b.addrs[id], b.wake
		b.mu.Unlock()
		if addr != "" {
			return addr, nil
		}
		select {
		case <-wake:
		case <-t.C:
			return "", errors.New("hapclient: accessory " + id + " not found via mDNS")
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// Discover is a one-shot Lookup for command-line tools. Long-running programs
// should keep a Browser instead (see Browser).
func Discover(ctx context.Context, id string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return NewBrowser(ctx).Lookup(ctx, id, timeout)
}

// FindCharacteristic returns "aid.iid" of the first characteristic of the
// given short HAP type (e.g. "11" for CurrentTemperature) in an /accessories
// document.
func FindCharacteristic(accessories []byte, typ string) (string, error) {
	var doc struct {
		Accessories []struct {
			AID      uint64 `json:"aid"`
			Services []struct {
				Characteristics []struct {
					IID  uint64 `json:"iid"`
					Type string `json:"type"`
				} `json:"characteristics"`
			} `json:"services"`
		} `json:"accessories"`
	}
	if err := json.Unmarshal(accessories, &doc); err != nil {
		return "", err
	}
	typ = strings.ToUpper(strings.TrimLeft(typ, "0"))
	for _, a := range doc.Accessories {
		for _, s := range a.Services {
			for _, c := range s.Characteristics {
				t := strings.ToUpper(c.Type)
				if i := strings.IndexByte(t, '-'); i >= 0 {
					if t[i:] != "-0000-1000-8000-0026BB765291" {
						continue // vendor-specific type
					}
					t = t[:i]
				}
				if strings.TrimLeft(t, "0") == typ {
					return strconv.FormatUint(a.AID, 10) + "." + strconv.FormatUint(c.IID, 10), nil
				}
			}
		}
	}
	return "", errors.New("hapclient: characteristic type " + typ + " not found")
}

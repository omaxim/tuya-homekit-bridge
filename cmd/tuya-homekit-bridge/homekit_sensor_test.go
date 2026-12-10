package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/brutella/hap"
	"github.com/brutella/hap/accessory"
	"github.com/omaxim/tuya-homekit-bridge/hapclient"
)

type testSensor struct {
	addr   string
	accPub ed25519.PublicKey
	store  hap.Store
	th     *accessory.Thermometer
}

func newController(id string) hapclient.Controller {
	seed := make([]byte, 32)
	rand.Read(seed)
	return hapclient.Controller{ID: id, Seed: seed}
}

type pairing struct {
	ctrl hapclient.Controller
	perm byte // 1 = admin
}

func pairingKey(id string) string { return hex.EncodeToString([]byte(id)) + ".pairing" }

// startTestSensor runs an in-process HAP temperature sensor that knows the
// given controllers.
func startTestSensor(t *testing.T, ctx context.Context, ctrls ...pairing) *testSensor {
	accPub, accPriv, _ := ed25519.GenerateKey(rand.Reader)
	st := hap.NewMemStore()
	kp, _ := json.Marshal(hap.KeyPair{Public: accPub, Private: accPriv})
	st.Set("keypair", kp)
	st.Set("uuid", []byte("AA:BB:CC:00:11:22"))
	for _, c := range ctrls {
		pr, _ := json.Marshal(hap.Pairing{Name: c.ctrl.ID, PublicKey: c.ctrl.PublicKey(), Permission: c.perm})
		st.Set(pairingKey(c.ctrl.ID), pr)
	}

	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	th := accessory.NewTemperatureSensor(accessory.Info{Name: "Sensor"})
	th.TempSensor.CurrentTemperature.SetValue(20.5)
	srv, _ := hap.NewServer(st, th.A)
	srv.Addr = addr
	go srv.ListenAndServe(ctx)
	for i := 0; i < 50; i++ {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return &testSensor{addr: addr, accPub: accPub, store: st, th: th}
}

func (s *testSensor) config(ctrl hapclient.Controller) HomeKitSensorConfig {
	return HomeKitSensorConfig{AccessoryID: "AA:BB:CC:00:11:22", AccessoryLTPK: hex.EncodeToString(s.accPub),
		ControllerID: ctrl.ID, ControllerSeed: hex.EncodeToString(ctrl.Seed), Address: s.addr}
}

func TestHomeKitSensorPolls(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctrl := newController("TEST-CONTROLLER")
	s := startTestSensor(t, ctx, pairing{ctrl, 0})

	cfg := s.config(ctrl)
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	got := make(chan float64, 4)
	h := newHomeKitSensor(cfg, func(v float64) { got <- v })
	h.poll(ctx)
	s.th.TempSensor.CurrentTemperature.SetValue(18)
	h.poll(ctx)
	if a, b := <-got, <-got; a != 20.5 || b != 18 {
		t.Fatalf("got %v, %v", a, b)
	}

	// Connection loss: the next poll reconnects.
	h.sess.Close()
	h.poll(ctx) // fails and drops the session
	h.poll(ctx)
	if v := <-got; v != 18 {
		t.Fatalf("after reconnect got %v", v)
	}
}

func TestHomeKitSensorRepairsWithAdminKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	admin := newController("ADMIN")
	ctrl := newController("BRIDGE")
	// The accessory knows only the admin, as after a HomePod restart.
	s := startTestSensor(t, ctx, pairing{admin, 1})

	cfg := s.config(ctrl)
	cfg.AdminControllerID, cfg.AdminControllerSeed = admin.ID, hex.EncodeToString(admin.Seed)
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	got := make(chan float64, 4)
	h := newHomeKitSensor(cfg, func(v float64) { got <- v })
	now := time.Now()
	h.now = func() time.Time { return now }

	h.poll(ctx)
	if !h.ok {
		t.Fatalf("poll failed, want re-paired")
	}
	if v := <-got; v != 20.5 {
		t.Fatalf("got %v", v)
	}
	var p hap.Pairing
	raw, err := s.store.Get(pairingKey(ctrl.ID))
	if err != nil || json.Unmarshal(raw, &p) != nil || p.Permission != 0 {
		t.Fatalf("re-added pairing = %+v, %v; want a non-admin pairing", p, err)
	}

	// Forgotten again: re-pairing is rate-limited.
	s.store.Delete(pairingKey(ctrl.ID))
	h.sess.Close()
	h.sess = nil
	now = now.Add(time.Minute)
	h.poll(ctx)
	if h.ok {
		t.Fatal("re-paired again within the rate limit")
	}
	now = now.Add(repairEvery)
	h.poll(ctx)
	if !h.ok {
		t.Fatal("did not re-pair after the rate limit")
	}
}

func TestHomeKitSensorNoAdminKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := startTestSensor(t, ctx, pairing{newController("ADMIN"), 1})
	h := newHomeKitSensor(s.config(newController("BRIDGE")), func(float64) {})
	if _, err := h.read(ctx); err == nil || !errors.Is(err, hapclient.ErrNotPaired) {
		t.Fatalf("err = %v, want ErrNotPaired", err)
	}
}

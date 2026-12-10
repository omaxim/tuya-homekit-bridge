package main

// HomeKit temperature source: the bridge acts as a (non-admin) HomeKit
// controller of a sensor accessory - typically the HomePod's built-in
// temperature sensor - and polls its CurrentTemperature. The pairing is
// created once with cmd/hap-pair (see docs/homepod-sensor.md).

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"time"

	"github.com/omaxim/tuya-homekit-bridge/hapclient"
)

// HomeKitSensorConfig is the output of hap-pair plus optional settings.
type HomeKitSensorConfig struct {
	AccessoryID    string   `json:"accessory_id"`
	AccessoryLTPK  string   `json:"accessory_ltpk"`  // 64 hex characters
	ControllerID   string   `json:"controller_id"`   // our pairing identifier
	ControllerSeed string   `json:"controller_seed"` // 64 hex characters, secret
	Address        string   `json:"address"`         // host:port; default: mDNS lookup by accessory_id
	Interval       Duration `json:"interval"`        // default 1m

	// Optional admin key of the Home (from hapkeys). If set, the bridge
	// re-adds its own pairing when the accessory forgets it, which a HomePod
	// can do after a restart. The admin key grants full control of the
	// whole Home on the local network: see docs/homepod-sensor.md.
	AdminControllerID   string `json:"admin_controller_id"`
	AdminControllerSeed string `json:"admin_controller_seed"` // 64 hex characters, secret
}

func (c *HomeKitSensorConfig) validate() error {
	if c.AccessoryID == "" || c.ControllerID == "" {
		return errors.New("homekit_sensor: accessory_id and controller_id are required")
	}
	if b, err := hex.DecodeString(c.AccessoryLTPK); err != nil || len(b) != 32 {
		return errors.New("homekit_sensor: accessory_ltpk must be 64 hex characters")
	}
	if b, err := hex.DecodeString(c.ControllerSeed); err != nil || len(b) != 32 {
		return errors.New("homekit_sensor: controller_seed must be 64 hex characters")
	}
	if (c.AdminControllerID == "") != (c.AdminControllerSeed == "") {
		return errors.New("homekit_sensor: admin_controller_id and admin_controller_seed go together")
	}
	if c.AdminControllerSeed != "" {
		if b, err := hex.DecodeString(c.AdminControllerSeed); err != nil || len(b) != 32 {
			return errors.New("homekit_sensor: admin_controller_seed must be 64 hex characters")
		}
	}
	if c.Interval.Duration == 0 {
		c.Interval.Duration = time.Minute
	}
	return nil
}

type homekitSensor struct {
	cfg   HomeKitSensorConfig
	acc   hapclient.Accessory
	ctrl  hapclient.Controller
	admin *hapclient.Controller // nil unless configured
	set   func(float64)
	now   func() time.Time

	lastRepair time.Time

	browser *hapclient.Browser // nil when cfg.Address is fixed
	sess    *hapclient.Session
	charID  string
	last    float64
	ok      bool
	lastErr string
}

func newHomeKitSensor(c HomeKitSensorConfig, set func(float64)) *homekitSensor {
	ltpk, _ := hex.DecodeString(c.AccessoryLTPK)
	seed, _ := hex.DecodeString(c.ControllerSeed)
	h := &homekitSensor{cfg: c, set: set, now: time.Now,
		acc:  hapclient.Accessory{ID: c.AccessoryID, LTPK: ltpk, Addr: c.Address},
		ctrl: hapclient.Controller{ID: c.ControllerID, Seed: seed}}
	if c.AdminControllerSeed != "" {
		aseed, _ := hex.DecodeString(c.AdminControllerSeed)
		h.admin = &hapclient.Controller{ID: c.AdminControllerID, Seed: aseed}
	}
	return h
}

// repairEvery limits how often the pairing is re-added with the admin key.
const repairEvery = 10 * time.Minute

// dial connects with the bridge's own key. If the accessory has forgotten it
// and an admin key is configured, it re-adds the pairing (as a non-admin
// user) and tries again.
func (h *homekitSensor) dial() (*hapclient.Session, error) {
	s, err := hapclient.Dial(h.acc, h.ctrl)
	if err == nil || !errors.Is(err, hapclient.ErrNotPaired) || h.admin == nil {
		return s, err
	}
	if !h.lastRepair.IsZero() && h.now().Sub(h.lastRepair) < repairEvery {
		return nil, err
	}
	h.lastRepair = h.now()
	a, aerr := hapclient.Dial(h.acc, *h.admin)
	if aerr != nil {
		return nil, fmt.Errorf("%v; re-pairing with the admin key failed: %w", err, aerr)
	}
	aerr = a.AddPairing(h.ctrl.ID, h.ctrl.PublicKey(), hapclient.PermissionUser)
	a.Close()
	if aerr != nil {
		return nil, fmt.Errorf("%v; re-adding the pairing failed: %w", err, aerr)
	}
	log.Printf("homekit sensor: %s had forgotten our pairing, re-added it with the admin key", h.acc.ID)
	return hapclient.Dial(h.acc, h.ctrl)
}

func (h *homekitSensor) connect(ctx context.Context) error {
	if h.browser != nil {
		addr, err := h.browser.Lookup(ctx, h.acc.ID, 10*time.Second)
		if err != nil {
			return err
		}
		h.acc.Addr = addr
	}
	s, err := h.dial()
	if err != nil {
		return err
	}
	if h.charID == "" {
		doc, err := s.Accessories()
		if err == nil {
			h.charID, err = hapclient.FindCharacteristic(doc, "11") // CurrentTemperature
		}
		if err != nil {
			s.Close()
			return err
		}
	}
	log.Printf("homekit sensor: connected to %s at %s", h.acc.ID, h.acc.Addr)
	h.sess = s
	return nil
}

func (h *homekitSensor) read(ctx context.Context) (float64, error) {
	if h.sess == nil {
		if err := h.connect(ctx); err != nil {
			return 0, err
		}
	}
	v, err := h.sess.Read(h.charID)
	if err == nil && len(v) != 1 {
		err = errors.New("unexpected reply")
	}
	if err != nil {
		h.sess.Close()
		h.sess = nil // reconnect (and re-discover the port) next time
		return 0, err
	}
	t, err := strconv.ParseFloat(string(v[0].Value), 64)
	if err != nil || math.IsNaN(t) || t < -30 || t > 60 {
		return 0, errors.New("implausible temperature " + string(v[0].Value))
	}
	return t, nil
}

func (h *homekitSensor) poll(ctx context.Context) {
	t, err := h.read(ctx)
	if err != nil {
		// Log when the failure starts or changes, not on every poll.
		if h.ok || err.Error() != h.lastErr {
			log.Printf("homekit sensor: %v", err)
		}
		h.ok, h.lastErr = false, err.Error()
		return
	}
	h.lastErr = ""
	if !h.ok || math.Abs(t-h.last) >= 0.1 {
		log.Printf("homekit sensor: %.1f °C", t)
	}
	h.ok, h.last = true, t
	h.set(t)
}

func (h *homekitSensor) run(ctx context.Context) {
	if h.cfg.Address == "" {
		h.browser = hapclient.NewBrowser(ctx)
	}
	h.ok = true // log the first error
	h.poll(ctx)
	tk := time.NewTicker(h.cfg.Interval.Duration)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			if h.sess != nil {
				h.sess.Close()
			}
			return
		case <-tk.C:
			h.poll(ctx)
		}
	}
}

package users

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
)

// What an API calls: the same rules as by address, and ids that belong to
// nobody or to somebody else change nothing.
func TestByID(t *testing.T) {
	t.Parallel()

	service, pool, keys := newKeysService(t)
	addUser(t, service, alice)
	addUser(t, service, bob)
	list, err := service.List(t.Context())
	if err != nil || len(list) != 2 {
		t.Fatalf("List() = %v, %v", list, err)
	}
	aliceID, bobID := list[0].ID, list[1].ID
	devices, err := service.Devices(t.Context(), bobID)
	if err != nil || len(devices) != 1 {
		t.Fatalf("Devices() = %v, %v", devices, err)
	}
	bobsPhone := devices[0].ID

	created, err := service.AddDevice(t.Context(), aliceID, " laptop ")
	if err != nil {
		t.Fatalf("AddDevice() error = %v", err)
	}
	devices, err = service.Devices(t.Context(), aliceID)
	if err != nil || len(devices) != 2 || devices[1] != created.Device {
		t.Errorf("Devices() = %+v, %v, want the last to be %+v", devices, err, created.Device)
	}
	if d := created.Device; d.Name != "laptop" || !d.CanSend || d.ID == 0 || d.CreatedAt.IsZero() || d.Label != created.AppPassword.Reveal()[:labelLength] {
		t.Errorf("AddDevice() device = %+v", d)
	}
	keys.wantWorking(t, "start", "key_1", "key_2", "key_3")

	const nobody = 999999
	for name, call := range map[string]func(ctx context.Context) error{
		"DisableID":    func(ctx context.Context) error { _, err := service.DisableID(ctx, nobody); return err },
		"EnableID":     func(ctx context.Context) error { _, err := service.EnableID(ctx, nobody); return err },
		"DeleteID":     func(ctx context.Context) error { return service.DeleteID(ctx, nobody, alice) },
		"Devices":      func(ctx context.Context) error { _, err := service.Devices(ctx, nobody); return err },
		"AddDevice":    func(ctx context.Context) error { _, err := service.AddDevice(ctx, nobody, "phone"); return err },
		"RevokeDevice": func(ctx context.Context) error { _, err := service.RevokeDevice(ctx, nobody, bobsPhone); return err },
		"RenewDevice":  func(ctx context.Context) error { _, err := service.RenewDevice(ctx, nobody, bobsPhone); return err },
	} {
		if err := call(t.Context()); !errors.Is(err, ErrNoUser) {
			t.Errorf("%s() of nobody error = %v, want ErrNoUser", name, err)
		}
	}
	if _, err := service.RevokeDevice(t.Context(), aliceID, bobsPhone); !errors.Is(err, ErrNoAppPassword) {
		t.Errorf("RevokeDevice() of another user's device error = %v", err)
	}
	if _, err := service.RenewDevice(t.Context(), aliceID, bobsPhone); !errors.Is(err, ErrNoAppPassword) {
		t.Errorf("RenewDevice() of another user's device error = %v", err)
	}
	for _, address := range []string{"", bob, "alice", alice + " "} {
		if err := service.DeleteID(t.Context(), aliceID, address); !errors.Is(err, ErrNotConfirmed) {
			t.Errorf("DeleteID() confirmed with %q error = %v", address, err)
		}
	}
	keys.wantWorking(t, "refused calls", "key_1", "key_2", "key_3")

	renewed, err := service.RenewDevice(t.Context(), aliceID, created.Device.ID)
	if err != nil || renewed.Address != alice || renewed.AppPassword != "" || renewed.SendingKey.Reveal() != "private-key_4" || renewed.Device != created.Device {
		t.Errorf("RenewDevice() = %+v, %v", renewed, err)
	}
	if user, err := service.RevokeDevice(t.Context(), aliceID, created.Device.ID); err != nil || user.Address != alice {
		t.Errorf("RevokeDevice() = %+v, %v", user, err)
	}
	if _, err := service.RenewDevice(t.Context(), aliceID, created.Device.ID); !errors.Is(err, ErrNoAppPassword) {
		t.Errorf("RenewDevice() of a revoked device error = %v", err)
	}
	if _, err := service.RevokeDevice(t.Context(), aliceID, created.Device.ID); !errors.Is(err, ErrNoAppPassword) {
		t.Errorf("RevokeDevice() twice error = %v", err)
	}
	keys.wantWorking(t, "renewed and revoked", "key_1", "key_2")

	// The change is made and tells who it was about, also when a key is left.
	keys.set(nil, downForAll)
	if user, err := service.DisableID(t.Context(), aliceID); !errors.Is(err, ErrKeyStillWorks) || user.Address != alice || !user.Disabled {
		t.Errorf("DisableID() while BunMail is down = %+v, %v", user, err)
	}
	if user, err := service.RevokeDevice(t.Context(), bobID, bobsPhone); !errors.Is(err, ErrKeyStillWorks) || user.Address != bob {
		t.Errorf("RevokeDevice() while BunMail is down = %+v, %v", user, err)
	}
	keys.set(down, nil)
	if user, err := service.EnableID(t.Context(), aliceID); err != nil || user.Address != alice || user.Disabled {
		t.Errorf("EnableID() = %+v, %v", user, err)
	}
	if _, err := service.AddDevice(t.Context(), aliceID, "tablet"); !errors.Is(err, ErrNoSendingKey) || !errors.Is(err, errDown) {
		t.Errorf("AddDevice() while BunMail is down error = %v", err)
	}
	if err := service.DeleteID(t.Context(), aliceID, "Alice@Example.com"); err != nil {
		t.Errorf("DeleteID() error = %v", err)
	}
	if n := count(t, pool, "users"); n != 1 {
		t.Errorf("%d users, want only bob", n)
	}
	keys.wantWorking(t, "the end")
}

// Two operators at once: one device with this name, and no key left over.
func TestAddDeviceAtOnce(t *testing.T) {
	t.Parallel()

	service, pool, keys := newKeysService(t)
	user, err := service.Create(t.Context(), alice)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	results := make([]error, 6)
	var calls sync.WaitGroup
	for i := range results {
		calls.Go(func() { _, results[i] = service.AddDevice(t.Context(), user.ID, "phone") })
	}
	calls.Wait()
	taken := len(slices.DeleteFunc(slices.Clone(results), func(err error) bool { return !errors.Is(err, ErrNameTaken) }))
	if taken != len(results)-1 || !slices.Contains(results, nil) {
		t.Errorf("results = %v, want one device and %d times ErrNameTaken", results, len(results)-1)
	}
	if n := count(t, pool, "app_passwords"); n != 1 || len(keys.working()) != 1 {
		t.Errorf("%d devices and the keys %v, want one", n, keys.working())
	}
}

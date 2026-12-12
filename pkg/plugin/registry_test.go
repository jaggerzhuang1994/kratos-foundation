package plugin

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestRegistryOrdersAndFreezesDeclarations(t *testing.T) {
	var r registry
	var calls []string
	fail := errors.New("invalid manifest")
	if err := r.register("z", func(Host) error { calls = append(calls, "z"); return fail }); err != nil {
		t.Fatal(err)
	}
	if err := r.register("a", func(Host) error { calls = append(calls, "a"); return nil }); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "", " trailing "} {
		if err := r.register(name, func(Host) error { return nil }); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	if err := r.register("nil", nil); err == nil {
		t.Fatal("accepted nil installer")
	}
	installs := r.snapshot()
	installs[0] = nil
	for i, install := range r.snapshot() {
		err := install(nil)
		if i == 0 && err != nil || i == 1 && (!errors.Is(err, fail) || !strings.Contains(err.Error(), "z")) {
			t.Fatal(err)
		}
	}
	if !slices.Equal(calls, []string{"a", "z"}) {
		t.Fatal(calls)
	}
	if err := r.register("late", func(Host) error { return nil }); err == nil {
		t.Fatal("registered after freeze")
	}
}

func TestRegistryConcurrentSnapshots(t *testing.T) {
	var r registry
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if err := r.register(fmt.Sprint(i), func(Host) error { return nil }); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for range 8 {
		wg.Go(func() {
			if n := len(r.snapshot()); n != 8 {
				t.Errorf("got %d installers", n)
			}
		})
	}
	wg.Wait()
}

func TestProtocolImportsLeaveDefaultRegistryEmpty(t *testing.T) {
	if len(Registered()) != 0 {
		t.Fatal("a protocol-only import registered an installer")
	}
	if err := Register("late", func(Host) error { return nil }); err == nil {
		t.Fatal("global registry accepted a late declaration")
	}
}

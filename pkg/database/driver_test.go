package database

import (
	"bytes"
	"slices"
	"sync"
	"testing"

	kratoslog "github.com/go-kratos/kratos/v2/log"
	foundationlog "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
)

func stubDriver(DriverConfig) (DriverConnection, error) {
	return DriverConnection{}, nil
}

func TestDriverRegistryNormalizesAndFreezes(t *testing.T) {
	registry := newDriverRegistry()
	if err := registry.register(" MySQL ", stubDriver, nil); err != nil {
		t.Fatal(err)
	}
	if got := registry.names(); !slices.Equal(got, []string{"mysql"}) {
		t.Fatalf("names = %v", got)
	}
	snapshot := registry.snapshotAndFreeze()
	if snapshot["mysql"] == nil {
		t.Fatal("snapshot omitted mysql")
	}
	if err := registry.register("sqlite3", stubDriver, nil); err == nil {
		t.Fatal("register succeeded after freeze")
	}
}

func TestDriverRegistryRejectsInvalidRegistration(t *testing.T) {
	registry := newDriverRegistry()
	if err := registry.register("", stubDriver, nil); err == nil {
		t.Fatal("empty name accepted")
	}
	if err := registry.register("mysql", nil, nil); err == nil {
		t.Fatal("nil factory accepted")
	}
	if err := registry.register("mysql", stubDriver, nil); err != nil {
		t.Fatal(err)
	}
	if err := registry.register("MYSQL", stubDriver, nil); err == nil {
		t.Fatal("duplicate normalized name accepted")
	}
}

func TestDriverRegistryConcurrentNames(t *testing.T) {
	registry := newDriverRegistry()
	for _, name := range []string{"mysql", "sqlite3"} {
		if err := registry.register(name, stubDriver, nil); err != nil {
			t.Fatal(err)
		}
	}
	var wait sync.WaitGroup
	for range 20 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_ = registry.names()
		}()
	}
	wait.Wait()
}

func TestDriverRegistryPublishesClassifiers(t *testing.T) {
	registry := newDriverRegistry()
	var wait sync.WaitGroup
	for _, name := range []string{"first", "second", "third"} {
		wait.Go(func() {
			if err := registry.register(name, stubDriver, func(error) error { return ErrDeadlock }); err != nil {
				t.Error(err)
			}
			for _, classify := range registry.errorClassifiers() {
				if classify(ErrLockWaitTimeout) != ErrDeadlock {
					t.Error("unexpected classification")
				}
			}
		})
	}
	wait.Wait()
	if got := len(registry.errorClassifiers()); got != 3 {
		t.Fatalf("classifier count = %d", got)
	}
}

func TestRegisterDriverPerformsNoLogIO(t *testing.T) {
	previous, previousRegistry := foundationlog.GetLogger(), databaseDrivers
	t.Cleanup(func() { foundationlog.SetLogger(previous); databaseDrivers = previousRegistry })
	databaseDrivers = newDriverRegistry()
	var buffer bytes.Buffer
	foundationlog.SetLogger(kratoslog.NewStdLogger(&buffer))
	opened := false
	factory := func(DriverConfig) (DriverConnection, error) { opened = true; return DriverConnection{}, nil }
	if err := RegisterDriver(" SQLite3 ", factory); err != nil {
		t.Fatal(err)
	}
	MustRegisterDriver("another", factory)
	if names := RegisteredDrivers(); !slices.Equal(names, []string{"another", "sqlite3"}) {
		t.Fatalf("registered names=%v", names)
	}
	if opened || buffer.Len() != 0 {
		t.Fatalf("registration executed factory or log I/O: opened=%v logs=%s", opened, buffer.String())
	}
	buffer.Reset()
	if err := RegisterDriver("sqlite3", stubDriver); err == nil {
		t.Fatal("duplicate accepted")
	}
	if buffer.Len() != 0 {
		t.Fatal("registration performed log I/O")
	}
}

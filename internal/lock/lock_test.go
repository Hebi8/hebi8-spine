package lock

import (
	"path/filepath"
	"testing"
)

func TestExclusiveLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compile.lock")
	first, err := AcquireExclusive(path)
	if err != nil {
		t.Fatal(err)
	}
	if l, ok, err := TryAcquireExclusive(path); err != nil || ok || l != nil {
		t.Fatalf("second writer acquired lock: %v %v %v", l, ok, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	l, ok, err := TryAcquireExclusive(path)
	if err != nil || !ok {
		t.Fatalf("cannot reacquire after close: %v %v", ok, err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

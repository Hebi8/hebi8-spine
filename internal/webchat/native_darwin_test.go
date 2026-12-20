package webchat

import (
	"runtime"
	"testing"
)

// Exercise the actual framework bindings without requesting TCC access or
// opening, querying or driving a user application.
func TestCoreFoundationStrings(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	api, err := loadAX()
	require(t, err)
	const sample = "测试 • Sample ✏️"
	s := api.newString(0, sample, utf8CF)
	defer api.release(s)
	if api.typeID(s) != api.strType || api.strType == api.boolType || api.arrayType == api.strType {
		t.Fatal("unexpected Core Foundation types")
	}
	buf := make([]byte, 4*api.stringLen(s)+1)
	if !api.readString(s, &buf[0], len(buf), utf8CF) || string(buf[:len(sample)]) != sample {
		t.Fatal("Unicode AX string round trip failed")
	}
}

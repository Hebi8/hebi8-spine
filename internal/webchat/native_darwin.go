package webchat

import (
	"errors"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// Load only in the collector, never on a Spine hot path. The collector
// does not launch, activate or drive the app and never prompts for access.
type axAPI struct {
	trusted                      func() bool
	create                       func(int32) uintptr
	copyAttr                     func(uintptr, uintptr, *uintptr) int32
	settable                     func(uintptr, uintptr, *uint8) int32
	timeout                      func(uintptr, float32) int32
	release                      func(uintptr)
	typeID                       func(uintptr) uintptr
	newString                    func(uintptr, string, uint32) uintptr
	stringLen                    func(uintptr) int
	readString                   func(uintptr, *byte, int, uint32) bool
	count                        func(uintptr) int
	at                           func(uintptr, int) uintptr
	boolean                      func(uintptr) bool
	strType, arrayType, boolType uintptr
	names                        map[string]uintptr
}

const utf8CF = 0x08000100

var loadAX = sync.OnceValues(func() (*axAPI, error) {
	_, err := purego.Dlopen("/System/Library/Frameworks/AppKit.framework/AppKit", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}
	lib, err := purego.Dlopen("/System/Library/Frameworks/ApplicationServices.framework/ApplicationServices", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}
	cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}
	a := &axAPI{names: map[string]uintptr{}}
	purego.RegisterLibFunc(&a.trusted, lib, "AXIsProcessTrusted")
	purego.RegisterLibFunc(&a.create, lib, "AXUIElementCreateApplication")
	purego.RegisterLibFunc(&a.copyAttr, lib, "AXUIElementCopyAttributeValue")
	purego.RegisterLibFunc(&a.settable, lib, "AXUIElementIsAttributeSettable")
	purego.RegisterLibFunc(&a.timeout, lib, "AXUIElementSetMessagingTimeout")
	purego.RegisterLibFunc(&a.release, cf, "CFRelease")
	purego.RegisterLibFunc(&a.typeID, cf, "CFGetTypeID")
	purego.RegisterLibFunc(&a.newString, cf, "CFStringCreateWithCString")
	purego.RegisterLibFunc(&a.stringLen, cf, "CFStringGetLength")
	purego.RegisterLibFunc(&a.readString, cf, "CFStringGetCString")
	purego.RegisterLibFunc(&a.count, cf, "CFArrayGetCount")
	purego.RegisterLibFunc(&a.at, cf, "CFArrayGetValueAtIndex")
	purego.RegisterLibFunc(&a.boolean, cf, "CFBooleanGetValue")
	var getType func() uintptr
	for name, target := range map[string]*uintptr{"CFStringGetTypeID": &a.strType, "CFArrayGetTypeID": &a.arrayType, "CFBooleanGetTypeID": &a.boolType} {
		purego.RegisterLibFunc(&getType, cf, name)
		*target = getType()
	}
	for _, name := range []string{
		"AXMainWindow", "AXChildren", "AXIdentifier", "AXRole", "AXSelected", "AXSelectedRows",
		"AXSelectedChildren", "AXExpanded", "AXValue", "AXDescription", "AXTitle", "com.google.GeminiMacOS",
	} {
		a.names[name] = a.newString(0, name, utf8CF)
	}
	return a, nil
})

func (a *axAPI) attr(el uintptr, name string) uintptr {
	var v uintptr
	if a.copyAttr(el, a.names[name], &v) != 0 {
		return 0
	}
	return v
}

func (a *axAPI) text(el uintptr, name string) string {
	v := a.attr(el, name)
	if v == 0 {
		return ""
	}
	defer a.release(v)
	if a.typeID(v) != a.strType {
		return ""
	}
	buf := make([]byte, 4*a.stringLen(v)+1)
	if !a.readString(v, &buf[0], len(buf), utf8CF) {
		return ""
	}
	return strings.TrimRight(string(buf), "\x00")
}

func (a *axAPI) flag(el uintptr, name string) bool {
	v := a.attr(el, name)
	if v == 0 {
		return false
	}
	defer a.release(v)
	return a.typeID(v) == a.boolType && a.boolean(v)
}

// The first and last walk read only selection and identifiers. Read display
// values only inside an enrolled view. An editable text area is never read.
func (a *axAPI) walk(el uintptr, body bool, depth int) axNode {
	n := axNode{role: a.text(el, "AXRole"), id: a.text(el, "AXIdentifier")}
	if depth > 50 {
		return n
	}
	if n.role == "AXRow" || n.role == "AXButton" || strings.HasPrefix(n.id, "sidebar.conversation.") {
		n.selected = a.flag(el, "AXSelected")
	}
	if n.role == "AXToolbar" || n.role == "AXLink" || n.role == "AXTextField" || n.role == "AXSecureTextField" {
		return n
	}
	if n.role == "AXButton" && a.flag(el, "AXExpanded") {
		n.expanded = true
		return n
	}
	if n.role == "AXList" {
		// A list may publish selection on the container instead of the row.
		for _, name := range []string{"AXSelectedRows", "AXSelectedChildren"} {
			rows := a.attr(el, name)
			if rows == 0 {
				continue
			}
			if a.typeID(rows) == a.arrayType {
				for i, count := 0, a.count(rows); i < count; i++ {
					child := a.walk(a.at(rows, i), false, depth+1)
					child.selected = true
					n.children = append(n.children, child)
				}
			}
			a.release(rows)
			if len(n.children) > 0 {
				return n
			}
		}
	}
	if body {
		switch n.role {
		case "AXHeading", "AXStaticText":
			n.value = a.text(el, "AXValue")
			if n.value == "" {
				n.value = a.text(el, "AXDescription")
			}
			if n.value == "" {
				n.value = a.text(el, "AXTitle")
			}
		case "AXTextArea":
			var yes uint8
			n.editable = a.settable(el, a.names["AXValue"], &yes) != 0 || yes != 0
			if !n.editable {
				n.value = a.text(el, "AXValue")
			}
		}
	}
	if n.role == "AXTextArea" || n.role == "AXStaticText" || n.role == "AXHeading" {
		return n
	}
	arr := a.attr(el, "AXChildren")
	if arr == 0 {
		return n
	}
	defer a.release(arr)
	if a.typeID(arr) != a.arrayType {
		return n
	}
	for i, count := 0, a.count(arr); i < count; i++ {
		n.children = append(n.children, a.walk(a.at(arr, i), body && n.role != "AXList", depth+1))
	}
	return n
}

func NativeView(allowed map[string]bool) (*View, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	a, err := loadAX()
	if err != nil {
		return nil, err
	}
	if err := NativeAccess(); err != nil {
		return nil, err
	}
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
	defer pool.Send(objc.RegisterName("drain"))
	apps := objc.ID(objc.GetClass("NSRunningApplication")).Send(objc.RegisterName("runningApplicationsWithBundleIdentifier:"), a.names["com.google.GeminiMacOS"])
	if apps.Send(objc.RegisterName("count")) != 1 {
		return nil, nil
	}
	pid := apps.Send(objc.RegisterName("firstObject")).Send(objc.RegisterName("processIdentifier"))
	el := a.create(int32(pid))
	if el == 0 {
		return nil, nil
	}
	defer a.release(el)
	a.timeout(el, 1)
	window := a.attr(el, "AXMainWindow")
	if window == 0 {
		return nil, nil
	}
	defer a.release(window)
	thread := uniqueThread(a.walk(window, false, 0))
	if thread == "" || !allowed[thread] {
		return nil, nil
	}
	view := readView(a.walk(window, true, 0), time.Now().UnixMilli())
	if view == nil || view.Thread != thread || uniqueThread(a.walk(window, false, 0)) != thread {
		return nil, nil
	}
	return view, nil
}

func NativeAccess() error {
	a, err := loadAX()
	if err != nil {
		return err
	}
	if !a.trusted() {
		return errors.New("macOS Accessibility access unavailable for this collector")
	}
	return nil
}

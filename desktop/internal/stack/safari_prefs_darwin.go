//go:build darwin

package stack

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

var (
	safariPrefsOnce sync.Once
	safariPrefsErr  error

	selAlloc                       objc.SEL
	selInitWithUTF8String          objc.SEL
	selRelease                     objc.SEL
	selLocalizedDescription        objc.SEL
	selUTF8String                  objc.SEL
	selShowPreferencesForExtension objc.SEL
)

func initSafariServices() error {
	safariPrefsOnce.Do(func() {
		if _, err := purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL); err != nil {
			safariPrefsErr = fmt.Errorf("load Foundation.framework: %w", err)
			return
		}
		if _, err := purego.Dlopen("/System/Library/Frameworks/SafariServices.framework/SafariServices", purego.RTLD_LAZY|purego.RTLD_GLOBAL); err != nil {
			safariPrefsErr = fmt.Errorf("load SafariServices.framework: %w", err)
			return
		}
		selAlloc = objc.RegisterName("alloc")
		selInitWithUTF8String = objc.RegisterName("initWithUTF8String:")
		selRelease = objc.RegisterName("release")
		selLocalizedDescription = objc.RegisterName("localizedDescription")
		selUTF8String = objc.RegisterName("UTF8String")
		selShowPreferencesForExtension = objc.RegisterName("showPreferencesForExtensionWithIdentifier:completionHandler:")
	})
	return safariPrefsErr
}

// OpenSafariExtensionPreferences invokes
// +[SFSafariApplication showPreferencesForExtensionWithIdentifier:completionHandler:]
// using purego/objc with CGO_ENABLED=0.
func OpenSafariExtensionPreferences(bundleID string) error {
	bundleID = strings.TrimSpace(bundleID)
	if bundleID == "" {
		return errors.New("safari extension bundle identifier is required")
	}
	if err := initSafariServices(); err != nil {
		return err
	}
	sfClass := objc.GetClass("SFSafariApplication")
	if sfClass == 0 {
		return errors.New("SFSafariApplication class unavailable")
	}
	nsStringClass := objc.GetClass("NSString")
	if nsStringClass == 0 {
		return errors.New("NSString class unavailable")
	}

	nsID := objc.ID(nsStringClass).Send(selAlloc).Send(selInitWithUTF8String, bundleID)
	if nsID == 0 {
		return errors.New("failed to allocate NSString for bundle identifier")
	}
	defer nsID.Send(selRelease)

	errCh := make(chan error, 1)
	block := objc.NewBlock(func(_ objc.Block, nsErr objc.ID) {
		var cbErr error
		if nsErr != 0 {
			desc := nsErr.Send(selLocalizedDescription)
			msg := ""
			if desc != 0 {
				msg = strings.TrimSpace(objc.Send[string](desc, selUTF8String))
			}
			if msg == "" {
				msg = "Safari could not open extension preferences"
			}
			cbErr = errors.New(msg)
		}
		select {
		case errCh <- cbErr:
		default:
		}
	})
	defer block.Release()

	objc.ID(sfClass).Send(selShowPreferencesForExtension, nsID, block)

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case err := <-errCh:
		return err
	case <-timer.C:
		return errors.New("timed out waiting for Safari extension preferences")
	}
}

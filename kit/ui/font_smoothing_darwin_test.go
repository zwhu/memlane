//go:build darwin

package ui

import (
	"runtime"
	"testing"

	"github.com/ebitengine/purego/objc"
)

func TestFontSmoothingDisabledInMemory(t *testing.T) {
	pool := darwinFontSmoothingPool()
	if pool == nil {
		t.Fatal("failed to load Objective-C autorelease pool")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	token := pool.push()
	defer pool.pop(token)

	defaults := objc.ID(objc.GetClass("NSUserDefaults")).Send(objc.RegisterName("standardUserDefaults"))
	if defaults == 0 {
		t.Fatal("NSUserDefaults.standardUserDefaults returned nil")
	}
	key := nsStringUTF8("AppleFontSmoothing")
	domainName := nsStringUTF8("NSArgumentDomain")

	// 1. Package init must have disabled AppleFontSmoothing in standardUserDefaults lookup.
	if defaults.Send(objc.RegisterName("objectForKey:"), key) == 0 {
		t.Fatal("AppleFontSmoothing key not present in NSUserDefaults after package init")
	}
	if got := objc.Send[int64](defaults, objc.RegisterName("integerForKey:"), key); got != 0 {
		t.Fatalf("AppleFontSmoothing = %d, want 0", got)
	}

	// 2. Calling disableDarwinFontSmoothing again preserves pre-existing keys in NSArgumentDomain.
	sentinelKey := nsStringUTF8("MemlaneFontSmoothingSentinel")
	sentinelVal := nsStringUTF8("keep-me")
	existing := defaults.Send(objc.RegisterName("volatileDomainForName:"), domainName)
	merged := objc.ID(objc.GetClass("NSMutableDictionary")).Send(objc.RegisterName("dictionaryWithDictionary:"), existing)
	merged.Send(objc.RegisterName("setObject:forKey:"), sentinelVal, sentinelKey)
	defaults.Send(objc.RegisterName("removeVolatileDomainForName:"), domainName)
	defaults.Send(objc.RegisterName("setVolatileDomain:forName:"), merged, domainName)
	defer func() {
		cur := defaults.Send(objc.RegisterName("volatileDomainForName:"), domainName)
		if cur == 0 {
			return
		}
		clean := objc.ID(objc.GetClass("NSMutableDictionary")).Send(objc.RegisterName("dictionaryWithDictionary:"), cur)
		clean.Send(objc.RegisterName("removeObjectForKey:"), sentinelKey)
		defaults.Send(objc.RegisterName("removeVolatileDomainForName:"), domainName)
		defaults.Send(objc.RegisterName("setVolatileDomain:forName:"), clean, domainName)
	}()

	if !disableDarwinFontSmoothing() {
		t.Fatal("disableDarwinFontSmoothing returned false on re-invocation")
	}
	if defaults.Send(objc.RegisterName("objectForKey:"), sentinelKey) == 0 {
		t.Fatal("disableDarwinFontSmoothing dropped pre-existing NSArgumentDomain key")
	}
	if got := objc.Send[int64](defaults, objc.RegisterName("integerForKey:"), key); got != 0 {
		t.Fatalf("AppleFontSmoothing after re-invocation = %d, want 0", got)
	}

	// 3. Verify value lives in volatile NSArgumentDomain and was NOT written to persistent app domain.
	vol := defaults.Send(objc.RegisterName("volatileDomainForName:"), domainName)
	if vol == 0 || vol.Send(objc.RegisterName("objectForKey:"), key) == 0 {
		t.Fatal("AppleFontSmoothing missing from volatile NSArgumentDomain")
	}
	bundle := objc.ID(objc.GetClass("NSBundle")).Send(objc.RegisterName("mainBundle"))
	if bundle != 0 {
		if bid := bundle.Send(objc.RegisterName("bundleIdentifier")); bid != 0 {
			if persistent := defaults.Send(objc.RegisterName("persistentDomainForName:"), bid); persistent != 0 {
				if persistent.Send(objc.RegisterName("objectForKey:"), key) != 0 {
					t.Fatal("AppleFontSmoothing must not be written to persistent domain on disk")
				}
			}
		}
	}
}

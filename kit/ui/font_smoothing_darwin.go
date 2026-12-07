//go:build darwin

package ui

import (
	"runtime"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

func init() {
	disableDarwinFontSmoothing()
}

type darwinAutoreleasePool struct {
	push func() uintptr
	pop  func(uintptr)
}

var darwinFontSmoothingPool = sync.OnceValue(func() *darwinAutoreleasePool {
	lib, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil
	}
	push, pushErr := purego.Dlsym(lib, "objc_autoreleasePoolPush")
	pop, popErr := purego.Dlsym(lib, "objc_autoreleasePoolPop")
	if pushErr != nil || popErr != nil || push == 0 || pop == 0 {
		return nil
	}
	if _, err := purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
		return nil
	}
	pool := &darwinAutoreleasePool{}
	purego.RegisterFunc(&pool.push, push)
	purego.RegisterFunc(&pool.pop, pop)
	return pool
})

func nsStringUTF8(s string) objc.ID {
	cls := objc.ID(objc.GetClass("NSString"))
	if cls == 0 {
		return 0
	}
	return cls.Send(objc.RegisterName("stringWithUTF8String:"), s)
}

// disableDarwinFontSmoothing sets AppleFontSmoothing=0 strictly in-memory inside
// this process's volatile NSArgumentDomain so CoreText uses crisp grayscale
// antialiasing instead of macOS LCD font smoothing, without touching disk plists
// or global user preferences.
func disableDarwinFontSmoothing() bool {
	pool := darwinFontSmoothingPool()
	if pool == nil {
		return false
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	token := pool.push()
	defer pool.pop(token)

	defaultsCls := objc.ID(objc.GetClass("NSUserDefaults"))
	dictCls := objc.ID(objc.GetClass("NSMutableDictionary"))
	numCls := objc.ID(objc.GetClass("NSNumber"))
	if defaultsCls == 0 || dictCls == 0 || numCls == 0 {
		return false
	}
	defaults := defaultsCls.Send(objc.RegisterName("standardUserDefaults"))
	if defaults == 0 {
		return false
	}
	domainName := nsStringUTF8("NSArgumentDomain")
	key := nsStringUTF8("AppleFontSmoothing")
	zero := numCls.Send(objc.RegisterName("numberWithInteger:"), int64(0))
	if domainName == 0 || key == 0 || zero == 0 {
		return false
	}

	existing := defaults.Send(objc.RegisterName("volatileDomainForName:"), domainName)
	var merged objc.ID
	if existing != 0 {
		merged = dictCls.Send(objc.RegisterName("dictionaryWithDictionary:"), existing)
	} else {
		merged = dictCls.Send(objc.RegisterName("dictionary"))
	}
	if merged == 0 {
		return false
	}
	merged.Send(objc.RegisterName("setObject:forKey:"), zero, key)
	defaults.Send(objc.RegisterName("removeVolatileDomainForName:"), domainName)
	defaults.Send(objc.RegisterName("setVolatileDomain:forName:"), merged, domainName)
	return true
}

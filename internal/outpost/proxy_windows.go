package outpost

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modWinHTTP              = windows.NewLazySystemDLL("winhttp.dll")
	procGetDefaultProxyConf = modWinHTTP.NewProc("WinHttpGetDefaultProxyConfiguration")
	modKernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalFree          = modKernel32.NewProc("GlobalFree")
)

const winhttpAccessTypeNamedProxy = 3

type winhttpProxyInfo struct {
	accessType  uint32
	proxy       *uint16
	proxyBypass *uint16
}

type machineProxy struct {
	proxy  *url.URL
	bypass []string
}

// winHTTPProxy is the machine's WinHTTP proxy (netsh winhttp set proxy), the
// one a service sees: a service account has no Internet Options of its own.
var winHTTPProxy = sync.OnceValue(func() machineProxy {
	var info winhttpProxyInfo
	if r, _, _ := procGetDefaultProxyConf.Call(uintptr(unsafe.Pointer(&info))); r == 0 {
		return machineProxy{}
	}
	defer func() {
		for _, p := range []*uint16{info.proxy, info.proxyBypass} {
			if p != nil {
				procGlobalFree.Call(uintptr(unsafe.Pointer(p)))
			}
		}
	}()
	if info.accessType != winhttpAccessTypeNamedProxy || info.proxy == nil {
		return machineProxy{}
	}
	mp := machineProxy{proxy: parseWinHTTPProxy(windows.UTF16PtrToString(info.proxy))}
	if info.proxyBypass != nil {
		mp.bypass = strings.FieldsFunc(strings.ToLower(windows.UTF16PtrToString(info.proxyBypass)), func(r rune) bool { return r == ';' || r == ' ' })
	}
	return mp
})

// parseWinHTTPProxy reads "host:port" or "http=host:port;https=host:port",
// preferring the https entry.
func parseWinHTTPProxy(s string) *url.URL {
	chosen := ""
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "https="); ok {
			chosen = v
			break
		}
		if !strings.Contains(part, "=") && chosen == "" {
			chosen = part
		}
	}
	if chosen == "" {
		return nil
	}
	if !strings.Contains(chosen, "://") {
		chosen = "http://" + chosen
	}
	u, err := url.Parse(chosen)
	if err != nil || u.Host == "" {
		return nil
	}
	return u
}

func systemProxy(r *http.Request) (*url.URL, error) {
	mp := winHTTPProxy()
	if mp.proxy == nil {
		return nil, nil
	}
	if bypassed(r.URL.Hostname(), mp.bypass) {
		return nil, nil
	}
	return mp.proxy, nil
}

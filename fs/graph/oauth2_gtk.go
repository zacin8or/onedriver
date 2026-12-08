//go:build linux && cgo
// +build linux,cgo

package graph

/*
#cgo linux pkg-config: webkit2gtk-4.1
#include "stdlib.h"
#include "oauth2_gtk.h"
*/
import "C"

import (
	"runtime"
	"sync"
	"unsafe"
)

type gtkAuthRequest struct {
	cfg     AuthConfig
	account string
	resp    chan string
}

var (
	gtkAuthOnce sync.Once
	gtkAuthCh   chan gtkAuthRequest
)

// runWebkitAuthWindow serializes all GTK/WebKit auth popup calls onto a single
// dedicated OS thread. GTK3 is not thread-safe, so concurrent calls from
// different goroutines/threads otherwise abort the process.
func runWebkitAuthWindow(a AuthConfig, accountName string) string {
	gtkAuthOnce.Do(func() {
		gtkAuthCh = make(chan gtkAuthRequest)
		go func() {
			runtime.LockOSThread()
			for req := range gtkAuthCh {
				cAuthURL := C.CString(getAuthURL(req.cfg))
				cAccountName := C.CString(req.account)
				cResponse := C.webkit_auth_window(cAuthURL, cAccountName)
				response := C.GoString(cResponse)
				C.free(unsafe.Pointer(cAuthURL))
				C.free(unsafe.Pointer(cAccountName))
				C.free(unsafe.Pointer(cResponse))
				req.resp <- response
			}
		}()
	})

	respCh := make(chan string, 1)
	gtkAuthCh <- gtkAuthRequest{cfg: a, account: accountName, resp: respCh}
	return <-respCh
}

// Fetch the auth code required as the first part of oauth2 authentication. Uses
// webkit2gtk to create a popup browser.
func getAuthCode(a AuthConfig, accountName string) (string, error) {
	response := runWebkitAuthWindow(a, accountName)
	return parseAuthCode(response)
}

// uriGetHost is exclusively here for testing because we cannot use CGo in tests,
// but can use functions that invoke CGo in tests.
func uriGetHost(uri string) string {
	input := C.CString(uri)
	defer C.free(unsafe.Pointer(input))

	host := C.uri_get_host(input)
	defer C.free(unsafe.Pointer(host))
	if host == nil {
		return ""
	}
	return C.GoString(host)
}

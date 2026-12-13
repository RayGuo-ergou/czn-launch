// SPDX-License-Identifier: GPL-3.0-only
//
//go:build linux && stdtls

package main

import (
	"crypto/tls"
	"net/http"
	"time"
)

// Plain Go TLS, no extra dependency: build with -tags stdtls. STOVE may reset
// these connections; if it does, use the default build.
func newHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		TLSClientConfig: &tls.Config{NextProtos: []string{"http/1.1"}},
	}
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

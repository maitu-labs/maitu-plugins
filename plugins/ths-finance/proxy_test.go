package main

import (
	"net/http"
	"testing"
)

func TestDomesticRequestsDirect(t *testing.T) {
	s := newService(options{cacheDir: t.TempDir()})
	for _, proxy := range []string{"http://localhost", ""} {
		s.configure(map[string]string{"_http_proxy": proxy})
		if s.current().http.Transport.(*http.Transport).Proxy != nil {
			t.Error("domestic requests should bypass both host and system proxies")
		}
	}
}

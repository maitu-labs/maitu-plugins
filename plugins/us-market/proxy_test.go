package main

import (
	"net/http"
	"testing"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

func TestOverseasProxy(t *testing.T) {
	p, s := newPlugin(prodBases, options{})
	for _, proxy := range []string{"http://localhost", ""} {
		if err := p.OnInit(t.Context(), mtplugin.Init{Config: map[string]string{"_http_proxy": proxy}}); err != nil {
			t.Fatal(err)
		}
		for _, c := range []*http.Client{s.f.client, s.research.jar} {
			tr, ok := c.Transport.(*http.Transport)
			if !ok || tr.Proxy == nil {
				t.Fatal("missing host proxy policy")
			}
			for _, base := range []string{prodBases.Yahoo, prodBases.YahooSummary, prodBases.YahooFC, prodBases.Nasdaq, prodBases.TencentQt, prodBases.TencentNews, prodBases.EMData} {
				req, err := http.NewRequest("GET", base, nil)
				if err != nil {
					t.Fatal(err)
				}
				got, err := tr.Proxy(req)
				want := proxy != "" && (base == prodBases.Yahoo || base == prodBases.YahooSummary || base == prodBases.YahooFC || base == prodBases.Nasdaq)
				if err != nil || (got != nil) != want || got != nil && got.String() != proxy {
					t.Errorf("wrong proxy decision for %s", req.URL.Hostname())
				}
			}
		}
	}
	if err := p.OnInit(t.Context(), mtplugin.Init{Config: map[string]string{"_http_proxy": "bad"}}); err == nil {
		t.Fatal("invalid proxy accepted")
	}
}

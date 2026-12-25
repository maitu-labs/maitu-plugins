package main

import (
	"net/http"
	"strings"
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
}

func TestInvalidProxyOnlyBlocksOverseas(t *testing.T) {
	p, s := newPlugin(prodBases, options{})
	for _, bad := range []string{"bad", "file://localhost", "http://localhost:70000", "http://localhost:", "http://localhost:0", "http://%invalid"} {
		if err := p.OnInit(t.Context(), mtplugin.Init{Config: map[string]string{"_http_proxy": bad}}); err != nil {
			t.Fatal("bad proxy blocked initialize")
		}
		for _, client := range []*http.Client{s.f.client, s.research.jar} {
			route := client.Transport.(*http.Transport).Proxy
			for _, base := range []string{prodBases.Yahoo, prodBases.Nasdaq, prodBases.TencentQt, prodBases.EMData} {
				req, err := http.NewRequest("GET", base, nil)
				if err != nil {
					t.Fatal(err)
				}
				proxy, err := route(req)
				if proxy != nil {
					t.Fatal("invalid proxy should never be used")
				}
				if base == prodBases.Yahoo || base == prodBases.Nasdaq {
					if err == nil || !strings.Contains(err.Error(), "海外代理") || strings.Contains(err.Error(), bad) {
						t.Error("missing or unsafe proxy error")
					}
				} else if err != nil {
					t.Fatal("domestic request blocked")
				}
			}
		}
		if report := s.status(); report.Status != mtplugin.StatusDegraded || !strings.Contains(report.Message, "海外代理") || strings.Contains(report.Message, bad) {
			t.Fatal("missing or unsafe health message")
		}
	}
	if err := p.OnInit(t.Context(), mtplugin.Init{}); err != nil || strings.Contains(s.status().Message, "海外代理") {
		t.Fatal("proxy error survived correction")
	}
}

func TestInvalidProxyCalendar(t *testing.T) {
	p, _ := newPlugin(prodBases, options{})
	var out strings.Builder
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":2,"config":{"_http_proxy":"bad"}}}
{"jsonrpc":"2.0","id":2,"method":"market.calendar","params":{"market":"US","from":"2026-12-24","to":"2026-12-26"}}
`
	if err := p.ServeIO(t.Context(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), `"error"`) || !strings.Contains(out.String(), "2026-12-24") {
		t.Fatal("local calendar unavailable")
	}
}

package mtplugin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHealthRecordAndSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 17, 14, 40, 0, 0, time.UTC)
	h := NewHealth()
	h.now = func() time.Time { return now }
	h.Record("b.example", 200, 180*time.Millisecond, nil)
	h.Record("a.example", 403, time.Millisecond, nil)
	h.Record("a.example", 429, time.Millisecond, nil)
	h.Record("a.example", 0, time.Millisecond, errors.New("timeout"))
	h.Record("a.example", 502, time.Millisecond, nil)
	h.Cooldown("a.example", now.Add(10*time.Minute))
	ups := h.Snapshot()
	if len(ups) != 2 || ups[0].Host != "a.example" {
		t.Fatalf("应按主机名排序：%+v", ups)
	}
	a, b := ups[0], ups[1]
	if a.Requests != 4 || a.Failures != 4 || a.Forbidden != 1 || a.RateLimited != 1 || a.LastStatus != 502 {
		t.Fatalf("a 统计错误：%+v", a)
	}
	if a.CooldownUntil == nil || *a.CooldownUntil != "2026-12-17T14:50:00Z" {
		t.Fatalf("冷却时间错误：%v", a.CooldownUntil)
	}
	if b.Requests != 1 || b.Failures != 0 || b.LastMs != 180 || b.LastAt == nil || *b.LastAt != "2026-12-17T14:40:00Z" || b.CooldownUntil != nil {
		t.Fatalf("b 统计错误：%+v", b)
	}
	if _, ok := h.InCooldown("a.example"); !ok {
		t.Fatal("a 应在冷却期")
	}
	now = now.Add(11 * time.Minute)
	if _, ok := h.InCooldown("a.example"); ok {
		t.Fatal("冷却应已到期")
	}
	if h.Snapshot()[0].CooldownUntil != nil {
		t.Fatal("到期后不再显示冷却时间")
	}
}

func TestBuildHealthReport(t *testing.T) {
	ok := Upstream{Host: "a", LastStatus: 200}
	bad := Upstream{Host: "b", LastStatus: 503}
	cases := []struct {
		ups  []Upstream
		want string
	}{
		{nil, StatusOK},
		{[]Upstream{ok}, StatusOK},
		{[]Upstream{ok, bad}, StatusDegraded},
		{[]Upstream{bad}, StatusDown},
	}
	for _, c := range cases {
		if got := BuildHealthReport(StatusReport{}, c.ups); got.Status != c.want || got.Upstreams == nil {
			t.Fatalf("%+v 期望 %s，实际 %+v", c.ups, c.want, got)
		}
	}
	got := BuildHealthReport(StatusReport{Status: StatusNotConfigured, Unauthorized: []string{"x"}}, []Upstream{ok})
	if got.Status != StatusNotConfigured || got.Unauthorized[0] != "x" {
		t.Fatalf("自报状态应优先：%+v", got)
	}
}

func TestHealthTransport(t *testing.T) {
	codes := []int{200, 403}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(codes[0])
		codes = codes[1:]
	}))
	defer srv.Close()
	h := NewHealth()
	c := &http.Client{Transport: h.Transport(nil)}
	for range 2 {
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	ups := h.Snapshot()
	if len(ups) != 1 || ups[0].Host != "127.0.0.1" || ups[0].Requests != 2 || ups[0].Forbidden != 1 {
		t.Fatalf("Transport 统计错误：%+v", ups)
	}
	h.Cooldown("127.0.0.1", time.Now().Add(time.Minute))
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if _, err := c.Do(req); !errors.Is(err, ErrCooldown) {
		t.Fatalf("冷却期内应直接返回 ErrCooldown：%v", err)
	}
	if h.Snapshot()[0].Requests != 2 {
		t.Fatal("冷却期内的请求不应计数")
	}
}

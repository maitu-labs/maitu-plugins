package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// indexServer 起一个假的线上索引：status 不是 200 时只回状态码。
func indexServer(t *testing.T, status int, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/registry.json"
}

func TestNextSerial(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		minSerial int64
		want      int64
	}{
		{"线上 404，用下限", http.StatusNotFound, "", 11, 11},
		{"线上序号更大，仍是线上加 1", http.StatusOK, `{"serial":25}`, 11, 26},
		{"线上加 1 正好等于下限", http.StatusOK, `{"serial":10}`, 11, 11},
		{"线上序号小于下限，用下限", http.StatusOK, `{"serial":3}`, 11, 11},
		{"没给下限，线上 404 从 1 开始", http.StatusNotFound, "", 0, 1},
		{"没给下限，线上加 1", http.StatusOK, `{"serial":10}`, 0, 11},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := nextSerial(t.Context(), http.DefaultClient, indexServer(t, tc.status, tc.body), tc.minSerial)
			if err != nil || got != tc.want {
				t.Fatalf("nextSerial = %d, %v；期望 %d", got, err, tc.want)
			}
		})
	}
}

// 没有 -previous 时（本地演练不走这里，但参数允许）行为和以前一样：从 1 开始，给了下限就用下限。
func TestNextSerialWithoutPrevious(t *testing.T) {
	if got, err := nextSerial(t.Context(), http.DefaultClient, "", 0); err != nil || got != 1 {
		t.Fatalf("nextSerial = %d, %v；期望 1", got, err)
	}
	if got, err := nextSerial(t.Context(), http.DefaultClient, "", 11); err != nil || got != 11 {
		t.Fatalf("nextSerial = %d, %v；期望 11", got, err)
	}
}

// 读取线上索引失败（不是 404）时必须报错：下限不能把“读不到”变成“从下限开始”，否则线上序号更大时会回退。
func TestNextSerialFailsWhenPreviousUnreadable(t *testing.T) {
	for name, u := range map[string]string{
		"HTTP 500":  indexServer(t, http.StatusInternalServerError, ""),
		"不是 JSON":   indexServer(t, http.StatusOK, "<html>"),
		"没有 serial": indexServer(t, http.StatusOK, `{}`),
	} {
		if got, err := nextSerial(t.Context(), http.DefaultClient, u, 11); err == nil {
			t.Fatalf("%s：应当报错，却得到 %d", name, got)
		}
	}
}

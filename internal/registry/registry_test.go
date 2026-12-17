package registry

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/schema"
)

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func manifestJSON(name, version string, extra string) string {
	return fmt.Sprintf(`{"name":%q,"kind":"metric_source","version":%q,"label":"Hello","runtime":"binary"%s}`, name, version, extra)
}

type fakeStore map[string][]byte

func (s fakeStore) fetch(_ context.Context, url string) ([]byte, error) {
	b, ok := s[url]
	if !ok {
		return nil, fmt.Errorf("404 %s", url)
	}
	return b, nil
}

// release 生成一个四平台齐全的 Release，并把安装包放进 store。
func release(t *testing.T, store fakeStore, name, version, mf string, published time.Time) Release {
	t.Helper()
	rel := Release{Tag: name + "/v" + version, PublishedAt: published, HTMLURL: "https://github.com/o/r/releases/tag/" + name + "%2Fv" + version}
	for _, p := range Platforms {
		bin := "plugin"
		if strings.HasPrefix(p, "windows/") {
			bin = "plugin.exe"
		}
		file := AssetName(name, version, p)
		url := "https://github.com/o/r/releases/download/" + name + "%2Fv" + version + "/" + file
		store[url] = makeZip(t, map[string]string{bin: "ELF", "plugin.json": mf, "LICENSE": "MIT"})
		rel.Assets = append(rel.Assets, Asset{Name: file, URL: url, Size: int64(len(store[url]))})
	}
	rel.Assets = append(rel.Assets, Asset{Name: "SHA256SUMS", URL: "https://github.com/o/r/x", Size: 1})
	return rel
}

func opts() Options {
	return Options{ID: "official", Name: "官方", Serial: 42, UpdatedAt: time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)}
}

func TestBuildKeepsNewestFiveAndCompatFields(t *testing.T) {
	store := fakeStore{}
	var rels []Release
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, v := range []string{"0.1.0", "0.1.1", "0.2.0", "0.10.0", "0.9.0", "0.1.2"} {
		rels = append(rels, release(t, store, "hello", v, manifestJSON("hello", v, ""), base.Add(time.Duration(i)*time.Hour)))
	}
	draft := release(t, store, "hello", "1.0.0", manifestJSON("hello", "1.0.0", ""), base)
	draft.Draft = true
	pre := release(t, store, "hello", "0.11.0", manifestJSON("hello", "0.11.0", ""), base)
	pre.Prerelease = true
	rels = append(rels, draft, pre, Release{Tag: "nightly"})
	rels = append(rels, release(t, store, "us-market", "0.1.0",
		`{"name":"us-market","kind":"market_source","version":"0.1.0","label":"美股行情","runtime":"binary","protocolVersion":2,"minHostVersion":"1.9.0","provides":["market_source"],"markets":["US"]}`, base))

	reg, err := Build(context.Background(), rels, store.fetch, opts())
	if err != nil {
		t.Fatal(err)
	}
	if reg.Schema != 2 || reg.Serial != 42 || reg.UpdatedAt != "2026-12-20T08:00:00Z" || len(reg.Plugins) != 2 {
		t.Fatalf("索引元信息错误：%+v", reg)
	}
	hello := reg.Plugins[1]
	if hello.ID != "metric_source/hello" {
		t.Fatalf("插件应按 ID 排序：%s", hello.ID)
	}
	var got []string
	for _, v := range hello.Versions {
		got = append(got, v.Version)
	}
	if strings.Join(got, ",") != "0.10.0,0.9.0,0.2.0,0.1.2,0.1.1" {
		t.Fatalf("应按语义化版本从新到旧保留 5 个，草稿与预发布不进索引：%v", got)
	}
	if hello.Version != "0.10.0" || hello.Downloads["linux/arm64"].SHA256 != hello.Versions[0].Downloads["linux/arm64"].SHA256 {
		t.Fatal("平铺的 version/downloads 应等于最新版本")
	}
	if hello.ProtocolVersion != 1 || hello.Versions[0].ProtocolVersion != 1 || hello.Runtime != "binary" {
		t.Fatalf("未声明 protocolVersion 应按 1：%+v", hello)
	}
	for _, p := range Platforms {
		d := hello.Versions[0].Downloads[p]
		sum := sha256.Sum256(store[d.URL])
		if d.SHA256 != hex.EncodeToString(sum[:]) || d.Size != int64(len(store[d.URL])) {
			t.Fatalf("%s 的 sha256/size 错误", p)
		}
	}
	us := reg.Plugins[0]
	if us.ID != "market_source/us-market" || us.ProtocolVersion != 2 || us.Versions[0].MinHostVersion != "1.9.0" || us.Markets[0] != "US" {
		t.Fatalf("v2 插件字段错误：%+v", us)
	}
	raw, err := Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.ValidateJSON(schema.Registry, "", raw); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(raw), "}\n") || strings.Contains(string(raw), `&`) {
		t.Fatal("输出应以换行结尾且不转义 HTML 字符")
	}
	// schema 1 的老主程序只读平铺字段，也要能解析出版本与安装包。
	var v1 struct {
		Plugins []struct {
			ID        string                          `json:"id"`
			Version   string                          `json:"version"`
			Downloads map[string]struct{ URL string } `json:"downloads"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &v1); err != nil || v1.Plugins[1].Version != "0.10.0" || v1.Plugins[1].Downloads["windows/amd64"].URL == "" {
		t.Fatalf("schema 1 兼容字段缺失：%v", err)
	}
	if tc := TrustedComment(reg); tc != "schema:2 id:official serial:42 updatedAt:2026-12-20T08:00:00Z file:registry.json" {
		t.Fatalf("可信注释：%s", tc)
	}
}

func TestBuildRejectsBadArtifacts(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cases := map[string]func(fakeStore) Release{
		"plugin.json 版本与 tag 不符": func(s fakeStore) Release {
			return release(t, s, "hello", "0.1.0", manifestJSON("hello", "0.1.1", ""), base)
		},
		"runtime 不是 binary": func(s fakeStore) Release {
			return release(t, s, "hello", "0.1.0", `{"name":"hello","kind":"metric_source","version":"0.1.0","runtime":"python"}`, base)
		},
		"清单不符合 Schema": func(s fakeStore) Release {
			return release(t, s, "hello", "0.1.0", `{"name":"hello","kind":"nope","version":"0.1.0"}`, base)
		},
		"设置了 entry": func(s fakeStore) Release {
			return release(t, s, "hello", "0.1.0", manifestJSON("hello", "0.1.0", `,"entry":"x"`), base)
		},
		"缺少二进制": func(s fakeStore) Release {
			rel := release(t, s, "hello", "0.1.0", manifestJSON("hello", "0.1.0", ""), base)
			s[rel.Assets[0].URL] = makeZip(t, map[string]string{"plugin.json": manifestJSON("hello", "0.1.0", "")})
			return rel
		},
		"各平台清单不一致": func(s fakeStore) Release {
			rel := release(t, s, "hello", "0.1.0", manifestJSON("hello", "0.1.0", ""), base)
			s[rel.Assets[1].URL] = makeZip(t, map[string]string{"plugin": "x", "plugin.json": manifestJSON("hello", "0.1.0", `,"label":"别的"`)})
			return rel
		},
		"资产名与 tag 不符": func(s fakeStore) Release {
			rel := release(t, s, "hello", "0.1.0", manifestJSON("hello", "0.1.0", ""), base)
			rel.Assets[0].Name = "hello_0.2.0_linux_amd64.zip"
			return rel
		},
		"下载失败": func(s fakeStore) Release {
			rel := release(t, s, "hello", "0.1.0", manifestJSON("hello", "0.1.0", ""), base)
			delete(s, rel.Assets[2].URL)
			return rel
		},
		"zip 含越界路径": func(s fakeStore) Release {
			rel := release(t, s, "hello", "0.1.0", manifestJSON("hello", "0.1.0", ""), base)
			s[rel.Assets[0].URL] = makeZip(t, map[string]string{"plugin": "x", "plugin.json": manifestJSON("hello", "0.1.0", ""), "../evil": "x"})
			return rel
		},
	}
	for name, mk := range cases {
		s := fakeStore{}
		if _, err := Build(context.Background(), []Release{mk(s)}, s.fetch, opts()); err == nil {
			t.Errorf("%s：应拒绝生成索引", name)
		}
	}
	if _, err := Build(context.Background(), nil, fakeStore{}.fetch, Options{ID: "official", Name: "x"}); err == nil {
		t.Error("serial 为 0 应报错")
	}
}

func TestParseTagAndCompare(t *testing.T) {
	if n, v, ok := ParseTag("us-market/v0.3.1"); !ok || n != "us-market" || v != "0.3.1" {
		t.Fatal("ParseTag 解析错误")
	}
	for _, bad := range []string{"v0.1.0", "hello/0.1.0", "hello/v0.1", "Hello/v0.1.0", "hello/v0.1.0-rc.1"} {
		if _, _, ok := ParseTag(bad); ok {
			t.Fatalf("%s 不应被接受", bad)
		}
	}
	if compareVersion("0.10.0", "0.9.0") <= 0 || compareVersion("1.0.0", "1.0.0") != 0 {
		t.Fatal("版本比较错误")
	}
}

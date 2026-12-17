package schema

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/dlclark/regexp2"
)

// 每个 Schema 文件都能编译，$defs 里的 examples 都符合自己的定义（文档与 Schema 自洽）。
func TestExamplesMatchDefinitions(t *testing.T) {
	entries, err := fs.ReadDir(FS(), ".")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".schema.json") {
			continue
		}
		raw, _ := fs.ReadFile(FS(), e.Name())
		var doc struct {
			Examples []json.RawMessage `json:"examples"`
			Defs     map[string]struct {
				Examples []json.RawMessage `json:"examples"`
			} `json:"$defs"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s：%v", e.Name(), err)
		}
		if _, err := Compile(e.Name(), ""); err != nil {
			t.Fatalf("%s 编译失败：%v", e.Name(), err)
		}
		for _, ex := range doc.Examples {
			if err := ValidateJSON(e.Name(), "", ex); err != nil {
				t.Errorf("%s 顶层示例：%v", e.Name(), err)
			}
			checked++
		}
		for def, d := range doc.Defs {
			if _, err := Compile(e.Name(), def); err != nil {
				t.Fatalf("%s#%s 编译失败：%v", e.Name(), def, err)
			}
			for _, ex := range d.Examples {
				if err := ValidateJSON(e.Name(), def, ex); err != nil {
					t.Errorf("%s#%s 示例：%v", e.Name(), def, err)
				}
				checked++
			}
		}
	}
	if checked < 20 {
		t.Fatalf("只检查了 %d 个示例，Schema 文件可能没有嵌入", checked)
	}
}

// 仓库里每个插件（含模板）的 plugin.json 都符合清单 Schema，且 name 与目录一致。
func TestPluginManifests(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("..", "..", "plugins", "*", "plugin.json"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("没有找到插件清单：%v", err)
	}
	for _, path := range dirs {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateJSON(Manifest, "", raw); err != nil {
			t.Errorf("%s：%v", path, err)
			continue
		}
		var m struct {
			Name    string `json:"name"`
			Runtime string `json:"runtime"`
			Entry   string `json:"entry"`
		}
		_ = json.Unmarshal(raw, &m)
		dir := filepath.Base(filepath.Dir(path))
		if dir != "_template" && m.Name != dir {
			t.Errorf("%s：name %q 与目录名不一致", path, m.Name)
		}
		if m.Runtime != "binary" || m.Entry != "" {
			t.Errorf("%s：官方插件 runtime 必须是 binary 且不设 entry", path)
		}
	}
}

func TestValidateRejects(t *testing.T) {
	if err := Validate(Lifecycle, "healthCheckResult", map[string]any{"status": "fine"}); err == nil {
		t.Fatal("未知 status 应校验失败")
	}
	if err := Validate(RPC, "error", map[string]any{"code": -32029, "message": "x", "data": map[string]any{"retryAfterSec": -1}}); err == nil {
		t.Fatal("负的 retryAfterSec 应校验失败")
	}
	if _, err := Compile("nope.json", ""); err == nil {
		t.Fatal("不存在的文件应报错")
	}
	defs, err := Defs(MarketSource)
	if err != nil || len(defs) == 0 {
		t.Fatalf("Defs：%v", err)
	}
}

// 所有 pattern 必须同时是合法的 Go RE2 与 ECMA-262 正则：主仓库用 Go 标准库，插件仓库按规范用 ECMAScript。
func TestPatternsPortable(t *testing.T) {
	entries, _ := fs.ReadDir(FS(), ".")
	n := 0
	for _, e := range entries {
		raw, _ := fs.ReadFile(FS(), e.Name())
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s：%v", e.Name(), err)
		}
		walkPatterns(doc, func(p string) {
			n++
			if _, err := regexp.Compile(p); err != nil {
				t.Errorf("%s：pattern %q 不是合法的 Go 正则：%v", e.Name(), p, err)
			}
			if _, err := regexp2.Compile(p, regexp2.ECMAScript); err != nil {
				t.Errorf("%s：pattern %q 不是合法的 ECMA-262 正则：%v", e.Name(), p, err)
			}
		})
	}
	if n == 0 {
		t.Fatal("没有找到任何 pattern")
	}
}

func walkPatterns(v any, fn func(string)) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if s, ok := child.(string); ok && k == "pattern" {
				fn(s)
				continue
			}
			walkPatterns(child, fn)
		}
	case []any:
		for _, child := range x {
			walkPatterns(child, fn)
		}
	}
}

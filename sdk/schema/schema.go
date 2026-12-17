// Package schema 内嵌插件协议 v2 的 JSON Schema，供契约测试、冒烟工具和 registry-gen 校验。
//
// 除 registry.schema.json 外，*.json 与主仓库 docs/plugin-protocol/schema/ 逐字节一致（CI 比对哈希），
// 修改协议时先改主仓库，再把文件原样拷过来。
package schema

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed *.json
var files embed.FS

// FS 返回内嵌的 Schema 文件。
func FS() fs.FS { return files }

// 常用的 Schema 文件名。
const (
	Manifest      = "manifest.schema.json"
	RPC           = "rpc.schema.json"
	Lifecycle     = "lifecycle.schema.json"
	MarketSource  = "market_source.schema.json"
	DatasetSource = "dataset_source.schema.json"
	NewsSource    = "news_source.schema.json"
	Registry      = "registry.schema.json"
)

var (
	compileOnce sync.Once
	compiler    *jsonschema.Compiler
	compileErr  error
	idByFile    = map[string]string{}

	cacheMu sync.Mutex
	cache   = map[string]*jsonschema.Schema{}
)

func load() (*jsonschema.Compiler, error) {
	compileOnce.Do(func() {
		c := jsonschema.NewCompiler()
		c.AssertFormat()
		// JSON Schema 的 pattern 是 ECMA-262 正则（如 \u0000），Go 标准库 regexp（RE2）不认，改用 ECMAScript 模式的 regexp2。
		c.UseRegexpEngine(ecmaRegexp)
		entries, err := fs.ReadDir(files, ".")
		if err != nil {
			compileErr = err
			return
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".schema.json") {
				continue
			}
			raw, err := files.ReadFile(e.Name())
			if err != nil {
				compileErr = err
				return
			}
			doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
			if err != nil {
				compileErr = fmt.Errorf("%s：%w", e.Name(), err)
				return
			}
			id := "mtplugin:///" + e.Name()
			if m, ok := doc.(map[string]any); ok {
				if s, ok := m["$id"].(string); ok && s != "" {
					id = s
				}
			}
			if err := c.AddResource(id, doc); err != nil {
				compileErr = fmt.Errorf("%s：%w", e.Name(), err)
				return
			}
			idByFile[e.Name()] = id
		}
		compiler = c
	})
	return compiler, compileErr
}

// Compile 编译 file 中的一个定义；def 为空表示整个文件（如 manifest），否则为 $defs 下的键名。
func Compile(file, def string) (*jsonschema.Schema, error) {
	c, err := load()
	if err != nil {
		return nil, err
	}
	id, ok := idByFile[file]
	if !ok {
		return nil, fmt.Errorf("没有 Schema 文件 %s", file)
	}
	ref := id
	if def != "" {
		ref += "#/$defs/" + escapePointer(def)
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if s := cache[ref]; s != nil {
		return s, nil
	}
	s, err := c.Compile(ref)
	if err != nil {
		return nil, err
	}
	cache[ref] = s
	return s, nil
}

func escapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// Validate 校验任意 Go 值（先序列化为 JSON）是否符合 file 中的定义 def。
func Validate(file, def string, v any) error {
	raw, ok := v.([]byte)
	if !ok {
		if r, isRaw := v.(json.RawMessage); isRaw {
			raw = r
		} else {
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}
			raw = b
		}
	}
	return ValidateJSON(file, def, raw)
}

// ValidateJSON 校验一段 JSON 是否符合 file 中的定义 def。
func ValidateJSON(file, def string, raw []byte) error {
	s, err := Compile(file, def)
	if err != nil {
		return err
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("不是合法 JSON：%w", err)
	}
	if err := s.Validate(inst); err != nil {
		name := file
		if def != "" {
			name += "#" + def
		}
		return fmt.Errorf("不符合 %s：%w", name, err)
	}
	return nil
}

// Defs 返回 file 中 $defs 的键名（排序后）。
func Defs(file string) ([]string, error) {
	raw, err := files.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(doc.Defs))
	for k := range doc.Defs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, nil
}

type ecmaRE struct{ re *regexp2.Regexp }

func (r ecmaRE) MatchString(s string) bool {
	ok, err := r.re.MatchString(s)
	return err == nil && ok
}

func (r ecmaRE) String() string { return r.re.String() }

func ecmaRegexp(expr string) (jsonschema.Regexp, error) {
	re, err := regexp2.Compile(expr, regexp2.ECMAScript)
	if err != nil {
		return nil, err
	}
	re.MatchTimeout = time.Second
	return ecmaRE{re}, nil
}

// Package mtplugin 是 market-thermometer 外部插件的 Go SDK（零第三方依赖）。
//
// 插件是独立的可执行文件，宿主通过标准输入输出上按行分隔的 JSON-RPC 2.0 与它通信：
//   - 宿主每次只发一个请求，等响应回来再发下一个；清单写了 maxConcurrency（大于 1）时，新版宿主会同时发多个，
//     SDK 把每个请求放进单独的协程处理，处理函数要能并行执行；
//   - 第一条请求是 initialize（下发协议版本与配置），最后一条是 shutdown；
//   - 标准输出只能写协议响应，日志一律写标准错误（SDK 会把 os.Stdout 重定向到 stderr，
//     误用 fmt.Println 也不会破坏协议）。
//
// 最小示例：
//
//	p := mtplugin.New("hello", "0.1.0")
//	mtplugin.Handle(p, "metric.fetch", func(ctx context.Context, req FetchReq) (FetchResp, error) { ... })
//	if err := p.Serve(); err != nil { log.Fatal(err) }
package mtplugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
)

// ProtocolVersion 是本 SDK 支持的最高协议版本。
const ProtocolVersion = 2

// MaxLine 是单条消息的上限，与宿主一致（32MB）。
const MaxLine = 32 << 20

// Handler 处理一个 RPC 方法。params 为宿主原样传来的参数（可能是 null）。
// 返回的结果会被序列化为 JSON；返回 *Error 时透传错误码。
type Handler func(ctx context.Context, params json.RawMessage) (any, error)

// Init 是宿主在 initialize 中下发的信息。
type Init struct {
	Protocol    int               // 宿主请求的协议版本（缺省按 1）
	HostVersion string            // 宿主版本，如 1.9.0、main-abc1234；协议 v1 宿主不发
	Config      map[string]string // 插件配置（清单 config 字段的取值），密钥类字段也在这里，不要打印
}

// InitResult 是协议 v2 下 initialize 的返回。协议 v1 宿主只收到 {}。
type InitResult struct {
	ProtocolVersion int      `json:"protocolVersion"`
	Capabilities    []string `json:"capabilities"`
	Markets         []string `json:"markets,omitempty"`
}

// Plugin 是一个插件的 RPC 服务端。零值不可用，用 New 或 FromManifest 创建。
type Plugin struct {
	Name    string
	Version string
	// MaxProtocol 是插件实现的最高协议版本，缺省为 ProtocolVersion。
	// 实际版本取宿主请求的版本与它的较小值。
	MaxProtocol int
	// Capabilities、Markets 在协议 v2 的 initialize 结果里回报给宿主。
	Capabilities []string
	Markets      []string
	// MaxConcurrency 是同时处理的请求数上限，与清单的 maxConcurrency 一致；不大于 1 时一次处理一个。
	MaxConcurrency int

	// OnInit 在每次 initialize 时调用（插件进程重启或配置变更后宿主都会重新 initialize）。
	// 返回错误时 initialize 失败，宿主会结束进程。
	OnInit func(ctx context.Context, init Init) error
	// Status 为内置 health.check 提供整体状态；为 nil 时按上游统计推断。
	Status func(ctx context.Context) StatusReport

	// Health 记录上游请求统计，内置 health.check 会带上它。
	Health *Health
	// Logger 写标准错误，前缀为插件名。
	Logger *log.Logger

	mu       sync.Mutex
	handlers map[string]Handler
	init     Init
	inited   bool
}

// StatusReport 是插件自报的整体状态，供内置 health.check 使用。
type StatusReport struct {
	Status       string   // StatusOK / StatusDegraded / StatusDown / StatusNotConfigured，空则按上游统计推断
	Message      string   // 白话说明
	Unauthorized []string // 未获授权的能力或数据集
}

// New 创建插件服务端。
func New(name, version string) *Plugin {
	return &Plugin{
		Name:     name,
		Version:  version,
		Health:   NewHealth(),
		Logger:   log.New(os.Stderr, "["+name+"] ", log.LstdFlags),
		handlers: map[string]Handler{},
	}
}

// Manifest 是 plugin.json 中 SDK 关心的字段。
type Manifest struct {
	Name            string   `json:"name"`
	Kind            string   `json:"kind"`
	Version         string   `json:"version"`
	ProtocolVersion int      `json:"protocolVersion,omitempty"`
	Provides        []string `json:"provides,omitempty"`
	Markets         []string `json:"markets,omitempty"`
	Capabilities    []string `json:"capabilities,omitempty"`
	MaxConcurrency  int      `json:"maxConcurrency,omitempty"`
}

// FromManifest 按 plugin.json 内容创建插件，名称、版本、能力与市场都以清单为准，
// 避免代码里再写一遍版本号。推荐用 //go:embed plugin.json 传入。
// 清单没有声明 protocolVersion 时按协议 v1 处理。
func FromManifest(raw []byte) (*Plugin, Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, m, fmt.Errorf("plugin.json 格式错误：%w", err)
	}
	if m.Name == "" || m.Version == "" {
		return nil, m, errors.New("plugin.json 缺少 name 或 version")
	}
	p := New(m.Name, m.Version)
	p.MaxProtocol = max(m.ProtocolVersion, 1)
	p.Capabilities = slices.Clone(m.Capabilities)
	p.Markets = slices.Clone(m.Markets)
	p.MaxConcurrency = m.MaxConcurrency
	return p, m, nil
}

// Handle 注册一个原始处理函数。同名方法后注册的覆盖先注册的。
// initialize 与 shutdown 由 SDK 处理，不能覆盖；health.check 可以覆盖内置实现。
func (p *Plugin) Handle(method string, h Handler) {
	if method == "initialize" || method == "shutdown" {
		panic("mtplugin: initialize/shutdown 由 SDK 处理，请使用 OnInit")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handlers == nil {
		p.handlers = map[string]Handler{}
	}
	p.handlers[method] = h
}

// Handle 注册一个带类型的处理函数：参数自动按 JSON 解码到 P（null 或缺省时为零值），
// 解码失败返回 CodeInvalidParams。
func Handle[P any, R any](p *Plugin, method string, fn func(ctx context.Context, params P) (R, error)) {
	p.Handle(method, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var params P
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &params); err != nil {
				return nil, InvalidParams("参数格式错误：" + err.Error())
			}
		}
		return fn(ctx, params)
	})
}

// Config 返回最近一次 initialize 下发的配置的副本。
func (p *Plugin) Config() map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]string, len(p.init.Config))
	for k, v := range p.init.Config {
		out[k] = v
	}
	return out
}

// Protocol 返回与宿主协商后的协议版本（initialize 之前为 0）。
func (p *Plugin) Protocol() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.inited {
		return 0
	}
	return p.negotiated(p.init.Protocol)
}

func (p *Plugin) negotiated(host int) int {
	maxP := p.MaxProtocol
	if maxP <= 0 {
		maxP = ProtocolVersion
	}
	return max(1, min(host, maxP, ProtocolVersion))
}

// Serve 在标准输入输出上运行协议循环，直到收到 shutdown 或标准输入关闭。
// 调用后 os.Stdout 指向标准错误，误打印到 stdout 的内容不会破坏协议。
func (p *Plugin) Serve() error {
	out := os.Stdout
	os.Stdout = os.Stderr
	return p.ServeIO(context.Background(), os.Stdin, out)
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// ServeIO 在给定的输入输出上运行协议循环（测试与嵌入用）。ctx 取消时处理中的请求收到取消信号，
// 循环在下一条请求前退出。
func (p *Plugin) ServeIO(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), MaxLine+1)
	bw := bufio.NewWriter(w)
	var writeMu sync.Mutex // 并行处理时，每条响应整行写出，不交错
	write := func(resp response) error {
		resp.JSONRPC = "2.0"
		b, err := json.Marshal(resp)
		if err != nil {
			b, _ = json.Marshal(response{JSONRPC: "2.0", ID: resp.ID, Error: &Error{Code: CodeInternal, Message: "结果无法序列化：" + err.Error()}})
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		if _, err := bw.Write(append(b, '\n')); err != nil {
			return err
		}
		return bw.Flush()
	}
	handle := func(req request) error {
		result, rerr := p.dispatch(ctx, req.Method, req.Params)
		resp := response{ID: req.ID}
		if rerr != nil {
			resp.Error = toError(rerr)
		} else {
			if result == nil {
				result = struct{}{}
			}
			resp.Result = result
		}
		return write(resp)
	}
	var (
		running  sync.WaitGroup
		slots    = make(chan struct{}, max(p.MaxConcurrency, 1))
		writeErr = make(chan error, 1) // 并行处理时第一个写失败：宿主已经不在了，循环退出
	)
	for sc.Scan() {
		if ctx.Err() != nil {
			return nil
		}
		select {
		case err := <-writeErr:
			return err
		default:
		}
		line := sc.Bytes()
		if len(trimSpace(line)) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			if err := write(response{ID: json.RawMessage("null"), Error: &Error{Code: CodeParseError, Message: "请求不是合法 JSON"}}); err != nil {
				return err
			}
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue // 通知：不回复（宿主目前不发通知）
		}
		if req.Method == "" {
			if err := write(response{ID: req.ID, Error: &Error{Code: CodeInvalidRequest, Message: "缺少 method"}}); err != nil {
				return err
			}
			continue
		}
		// initialize 与 shutdown 不与别的请求并行：前者答完宿主才会发别的，后者答完就退出。
		if p.MaxConcurrency > 1 && req.Method != "initialize" && req.Method != "shutdown" {
			slots <- struct{}{}
			running.Go(func() {
				defer func() { <-slots }()
				if err := handle(req); err != nil {
					select {
					case writeErr <- err:
					default:
					}
				}
			})
			continue
		}
		if err := handle(req); err != nil {
			return err
		}
		if req.Method == "shutdown" {
			return nil
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("读取宿主请求失败：%w", err)
	}
	// 标准输入关了，说明宿主已经不在：先取消还在跑的请求再等它们收尾，不让进程为没人要的结果多留几十秒
	cancel()
	running.Wait()
	select {
	case err := <-writeErr:
		return err
	default:
		return nil
	}
}

func (p *Plugin) dispatch(ctx context.Context, method string, params json.RawMessage) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			p.logf("处理 %s 时 panic：%v\n%s", method, r, debug.Stack())
			result, err = nil, &Error{Code: CodeInternal, Message: fmt.Sprintf("插件内部错误（%s）", method)}
		}
	}()
	switch method {
	case "initialize":
		return p.initialize(ctx, params)
	case "shutdown":
		return struct{}{}, nil
	}
	p.mu.Lock()
	h := p.handlers[method]
	p.mu.Unlock()
	if h == nil && method == "health.check" {
		return p.healthCheck(ctx), nil
	}
	if h == nil {
		return nil, &Error{Code: CodeMethodNotFound, Message: "方法不存在：" + method}
	}
	return h(ctx, params)
}

func (p *Plugin) initialize(ctx context.Context, raw json.RawMessage) (any, error) {
	var params struct {
		Protocol    int                        `json:"protocol"`
		HostVersion string                     `json:"hostVersion"`
		Config      map[string]json.RawMessage `json:"config"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, InvalidParams("initialize 参数格式错误：" + err.Error())
		}
	}
	init := Init{Protocol: max(params.Protocol, 1), HostVersion: params.HostVersion, Config: map[string]string{}}
	for k, v := range params.Config {
		init.Config[k] = configString(v)
	}
	if p.OnInit != nil {
		if err := p.OnInit(ctx, init); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	p.init, p.inited = init, true
	proto := p.negotiated(init.Protocol)
	p.mu.Unlock()
	if proto < 2 {
		return struct{}{}, nil // 协议 v1：宿主只认 {}
	}
	caps := p.Capabilities
	if caps == nil {
		caps = []string{}
	}
	return InitResult{ProtocolVersion: proto, Capabilities: caps, Markets: p.Markets}, nil
}

// configString 把配置值统一转成字符串：宿主下发的是字符串，数字和布尔也按字面量接受。
func configString(v json.RawMessage) string {
	var s string
	if err := json.Unmarshal(v, &s); err == nil {
		return s
	}
	var n json.Number
	if err := json.Unmarshal(v, &n); err == nil {
		return n.String()
	}
	var b bool
	if err := json.Unmarshal(v, &b); err == nil {
		return strconv.FormatBool(b)
	}
	return ""
}

func (p *Plugin) healthCheck(ctx context.Context) HealthReport {
	var st StatusReport
	if p.Status != nil {
		st = p.Status(ctx)
	}
	var ups []Upstream
	if p.Health != nil {
		ups = p.Health.Snapshot()
	}
	return BuildHealthReport(st, ups)
}

func toError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

func (p *Plugin) logf(format string, args ...any) {
	if p.Logger != nil {
		p.Logger.Printf(format, args...)
	}
}

// Logf 写一行日志到标准错误（宿主管理页可见最近 50 行）。不要打印密钥与签名地址。
func (p *Plugin) Logf(format string, args ...any) { p.logf(format, args...) }

func trimSpace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r') {
		b = b[1:]
	}
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

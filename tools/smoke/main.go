// smoke 启动一个插件可执行文件，按宿主的方式走一遍协议并用协议 Schema 校验回包：
//
//  1. initialize {protocol: 1} → 必须回 {}；health.check；可选的额外调用；shutdown 后进程须在 5 秒内退出；
//  2. 再启动一次，initialize {protocol: 2, hostVersion} → 回包须符合 initializeResult（v1 插件回 {} 也合法）。
//
// 用法：go run ./tools/smoke -bin dist/plugin [-call metric.fetch -params '{"metric":"hello.demo","from":"2026-12-01","to":"2026-12-05"}']
// 也可以 -zip 指定安装包，工具会解压到临时目录再运行。
package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/schema"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("smoke: ")
	bin := flag.String("bin", "", "插件可执行文件")
	zipPath := flag.String("zip", "", "插件安装包（与 -bin 二选一）")
	call := flag.String("call", "", "额外调用的方法")
	params := flag.String("params", "{}", "额外调用的参数（JSON）")
	flag.Parse()
	if *zipPath != "" {
		dir, err := os.MkdirTemp("", "smoke-")
		if err != nil {
			log.Fatal(err)
		}
		defer os.RemoveAll(dir)
		if err := unzip(*zipPath, dir); err != nil {
			log.Fatal(err)
		}
		name := "plugin"
		if runtime.GOOS == "windows" {
			name = "plugin.exe"
		}
		*bin = filepath.Join(dir, name)
		raw, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
		if err != nil {
			log.Fatal("安装包缺少 plugin.json")
		}
		if err := schema.ValidateJSON(schema.Manifest, "", raw); err != nil {
			log.Fatal(err)
		}
		log.Printf("plugin.json 符合清单 Schema")
	}
	if *bin == "" {
		log.Fatal("需要 -bin 或 -zip")
	}
	abs, err := filepath.Abs(*bin)
	if err != nil {
		log.Fatal(err)
	}
	if err := session(abs, 1, *call, *params); err != nil {
		log.Fatal(err)
	}
	if err := session(abs, 2, "", ""); err != nil {
		log.Fatal(err)
	}
	log.Printf("通过")
}

type client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan []byte
	nextID int
}

func start(bin string) (*client, error) {
	cmd := exec.Command(bin)
	cmd.Dir = filepath.Dir(bin)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &client{cmd: cmd, stdin: stdin, lines: make(chan []byte, 16)}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 32<<20+1)
		for sc.Scan() {
			c.lines <- bytes.Clone(sc.Bytes())
		}
		close(c.lines)
	}()
	return c, nil
}

// roundTrip 发一个请求，返回 result 或 error 原文；stdout 上出现任何非协议输出都算失败。
func (c *client) roundTrip(method string, params any) (result, rpcErr json.RawMessage, err error) {
	c.nextID++
	req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": method, "params": params})
	if err := schema.Validate(schema.RPC, "request", req); err != nil {
		return nil, nil, err
	}
	if _, err := c.stdin.Write(append(req, '\n')); err != nil {
		return nil, nil, err
	}
	select {
	case line, ok := <-c.lines:
		if !ok {
			return nil, nil, fmt.Errorf("%s：插件进程退出", method)
		}
		if err := schema.ValidateJSON(schema.RPC, "response", line); err != nil {
			return nil, nil, fmt.Errorf("%s 的响应：%w（原文 %.200s）", method, err, line)
		}
		var resp struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(line, &resp); err != nil {
			return nil, nil, err
		}
		if resp.ID != c.nextID {
			return nil, nil, fmt.Errorf("%s：响应 id %d 与请求 %d 不一致", method, resp.ID, c.nextID)
		}
		return resp.Result, resp.Error, nil
	case <-time.After(30 * time.Second):
		return nil, nil, fmt.Errorf("%s：30 秒没有响应", method)
	}
}

func session(bin string, protocol int, call, params string) error {
	c, err := start(bin)
	if err != nil {
		return err
	}
	defer func() { _ = c.cmd.Process.Kill() }()
	init := map[string]any{"protocol": protocol, "config": map[string]string{}}
	if protocol >= 2 {
		init["hostVersion"] = "1.9.0"
	}
	if err := schema.Validate(schema.Lifecycle, "initializeParams", init); err != nil {
		return err
	}
	res, rerr, err := c.roundTrip("initialize", init)
	if err != nil {
		return err
	}
	if rerr != nil {
		return fmt.Errorf("initialize 返回错误：%s", rerr)
	}
	if protocol == 1 && strings.TrimSpace(string(res)) != "{}" {
		return fmt.Errorf("协议 v1 的 initialize 必须回 {}，实际 %s", res)
	}
	if err := schema.ValidateJSON(schema.Lifecycle, "initializeResult", res); err != nil {
		return err
	}
	log.Printf("protocol %d initialize → %s", protocol, res)

	res, rerr, err = c.roundTrip("health.check", map[string]any{})
	if err != nil {
		return err
	}
	if rerr != nil {
		return fmt.Errorf("health.check 返回错误：%s", rerr)
	}
	if err := schema.ValidateJSON(schema.Lifecycle, "healthCheckResult", res); err != nil {
		return err
	}
	log.Printf("health.check → %s", res)

	if call != "" {
		var p any
		if err := json.Unmarshal([]byte(params), &p); err != nil {
			return fmt.Errorf("-params 不是合法 JSON：%w", err)
		}
		res, rerr, err = c.roundTrip(call, p)
		if err != nil {
			return err
		}
		if rerr != nil {
			return fmt.Errorf("%s 返回错误：%s", call, rerr)
		}
		log.Printf("%s → %.300s", call, res)
	}

	res, rerr, err = c.roundTrip("shutdown", nil)
	if err != nil {
		return err
	}
	if rerr != nil {
		return fmt.Errorf("shutdown 返回错误：%s", rerr)
	}
	_ = c.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- c.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("shutdown 后进程异常退出：%w", err)
		}
	case <-time.After(5 * time.Second):
		return fmt.Errorf("shutdown 后 5 秒进程仍未退出")
	}
	return nil
}

func unzip(path, dir string) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if strings.Contains(f.Name, "..") || strings.ContainsAny(f.Name, `/\`) {
			return fmt.Errorf("安装包含非根目录或非法路径 %q", f.Name)
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(rc, 64<<20))
		rc.Close()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if f.Name == "plugin" || f.Name == "plugin.exe" {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(dir, f.Name), data, mode); err != nil {
			return err
		}
	}
	return nil
}

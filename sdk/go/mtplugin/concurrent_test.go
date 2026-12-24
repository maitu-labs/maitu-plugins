package mtplugin

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

type pipeHost struct {
	t   *testing.T
	in  *io.PipeWriter
	out *bufio.Scanner
	end chan error
}

func startPipe(t *testing.T, p *Plugin) *pipeHost {
	t.Helper()
	ir, iw := io.Pipe()
	or, ow := io.Pipe()
	h := &pipeHost{t: t, in: iw, out: bufio.NewScanner(or), end: make(chan error, 1)}
	h.out.Buffer(nil, 1<<20)
	go func() { h.end <- p.ServeIO(context.Background(), ir, ow); _ = ow.Close() }()
	return h
}

func (h *pipeHost) send(id int, method string) {
	h.t.Helper()
	if _, err := fmt.Fprintf(h.in, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":{}}`+"\n", id, method); err != nil {
		h.t.Fatal(err)
	}
}

func (h *pipeHost) next() int {
	h.t.Helper()
	if !h.out.Scan() {
		h.t.Fatal("没有响应")
	}
	var r struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(h.out.Bytes(), &r); err != nil {
		h.t.Fatalf("%v：%s", err, h.out.Text())
	}
	return r.ID
}

func blockingPlugin(concurrency int) (*Plugin, chan struct{}) {
	p := New("demo", "0.1.0")
	p.MaxConcurrency = concurrency
	release := make(chan struct{})
	Handle(p, "slow", func(context.Context, struct{}) (struct{}, error) { <-release; return struct{}{}, nil })
	Handle(p, "fast", func(context.Context, struct{}) (string, error) { return strings.Repeat("x", 100_000), nil })
	return p, release
}

// 一个请求在等上游时，后来的请求先答；关闭输入后等正在处理的答完。
func TestConcurrentRequestsDoNotBlockEachOther(t *testing.T) {
	p, release := blockingPlugin(4)
	h := startPipe(t, p)
	h.send(1, "initialize")
	if id := h.next(); id != 1 {
		t.Fatalf("initialize 应先答：%d", id)
	}
	h.send(2, "slow")
	h.send(3, "fast")
	h.send(4, "fast")
	got := map[int]bool{h.next(): true, h.next(): true}
	if !got[3] || !got[4] {
		t.Fatalf("慢请求挡住了别的请求：%v", got)
	}
	_ = h.in.Close()
	close(release)
	if id := h.next(); id != 2 {
		t.Fatalf("输入关闭后应等正在处理的答完：%d", id)
	}
	if err := <-h.end; err != nil {
		t.Fatal(err)
	}
}

// 有请求还在处理时收到 shutdown：马上退出，不等它。
func TestShutdownDoesNotWaitForRunning(t *testing.T) {
	p, release := blockingPlugin(4)
	defer close(release)
	h := startPipe(t, p)
	h.send(1, "slow")
	h.send(2, "shutdown")
	if id := h.next(); id != 2 {
		t.Fatalf("shutdown 应马上答：%d", id)
	}
	select {
	case err := <-h.end:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown 之后没有退出")
	}
}

// 标准输入关了（宿主已经不在）：还在等上游的请求马上收到取消，进程不为它们多留。
func TestEOFCancelsRunning(t *testing.T) {
	p := New("demo", "0.1.0")
	p.MaxConcurrency = 4
	started := make(chan struct{})
	Handle(p, "wait", func(ctx context.Context, _ struct{}) (struct{}, error) {
		close(started)
		select {
		case <-ctx.Done():
			return struct{}{}, ctx.Err()
		case <-time.After(10 * time.Second):
			return struct{}{}, nil
		}
	})
	h := startPipe(t, p)
	h.send(1, "wait")
	<-started
	start := time.Now()
	_ = h.in.Close()
	if id := h.next(); id != 1 {
		t.Fatalf("取消后也应答完：%d", id)
	}
	if err := <-h.end; err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("应马上取消，等了 %v", d)
	}
}

// 没有声明 maxConcurrency：一次处理一个，按顺序答。
func TestSerialByDefault(t *testing.T) {
	p, release := blockingPlugin(0)
	h := startPipe(t, p)
	h.send(1, "slow")
	go func() { time.Sleep(50 * time.Millisecond); close(release) }()
	go h.send(2, "fast")
	if a, b := h.next(), h.next(); a != 1 || b != 2 {
		t.Fatalf("应按顺序答：%d %d", a, b)
	}
}

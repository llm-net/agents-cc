package devchat

// 驱动测试共用的假进程：测试扮演节点上的 CLI——从 In 读驱动写来的行，往 Out 写 CLI 的输出。

import (
	"bufio"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"
)

type fakeProc struct {
	inR  *io.PipeReader
	inW  *io.PipeWriter
	outR *io.PipeReader
	outW *io.PipeWriter
	in   *bufio.Reader

	once sync.Once
	done chan struct{}
}

func newFakeProc() *fakeProc {
	p := &fakeProc{done: make(chan struct{})}
	p.inR, p.inW = io.Pipe()
	p.outR, p.outW = io.Pipe()
	p.in = bufio.NewReaderSize(p.inR, 1<<20)
	return p
}

func (p *fakeProc) Stdin() io.Writer      { return p.inW }
func (p *fakeProc) Stdout() io.Reader     { return p.outR }
func (p *fakeProc) CloseStdin() error     { return p.inW.Close() }
func (p *fakeProc) Done() <-chan struct{} { return p.done }
func (p *fakeProc) StderrTail() string    { return "" }

// Exit 模拟进程退出：stdout EOF、Done 关闭。
func (p *fakeProc) Exit() {
	p.once.Do(func() {
		_ = p.outW.Close()
		close(p.done)
	})
}

// Recv 读驱动写来的下一行 JSON（5 秒超时）。stdin 被关时返回 nil。
func (p *fakeProc) Recv(t *testing.T) map[string]any {
	t.Helper()
	type res struct {
		line []byte
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		line, err := p.in.ReadBytes('\n')
		ch <- res{line, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil
		}
		var m map[string]any
		if err := json.Unmarshal(r.line, &m); err != nil {
			t.Fatalf("驱动写了非 JSON 行：%q", r.line)
		}
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("等驱动的下一行超时")
		return nil
	}
}

// Send 以 CLI 的身份往 stdout 写一行 JSON。
func (p *fakeProc) Send(t *testing.T, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.outW.Write(append(b, '\n')); err != nil {
		t.Fatalf("写假 CLI 输出：%v", err)
	}
}

// recSink 记下驱动报来的全部事实。
type recSink struct {
	mu        sync.Mutex
	deltas    []string
	messages  []string
	reasoning []string
	commands  []recCommand
	files     [][2]string
	tools     [][2]string
	usageIn   int64
	usageOut  int64
}

type recCommand struct {
	Command, Output string
	ExitCode        *int
	Dur             time.Duration
}

func (s *recSink) Delta(text string) { s.mu.Lock(); s.deltas = append(s.deltas, text); s.mu.Unlock() }
func (s *recSink) Message(text string) {
	s.mu.Lock()
	s.messages = append(s.messages, text)
	s.mu.Unlock()
}
func (s *recSink) Reasoning(text string) {
	s.mu.Lock()
	s.reasoning = append(s.reasoning, text)
	s.mu.Unlock()
}
func (s *recSink) Command(command, output string, exitCode *int, dur time.Duration) {
	s.mu.Lock()
	s.commands = append(s.commands, recCommand{command, output, exitCode, dur})
	s.mu.Unlock()
}
func (s *recSink) FileChange(path, action string) {
	s.mu.Lock()
	s.files = append(s.files, [2]string{path, action})
	s.mu.Unlock()
}
func (s *recSink) ToolUse(name, target string) {
	s.mu.Lock()
	s.tools = append(s.tools, [2]string{name, target})
	s.mu.Unlock()
}
func (s *recSink) Usage(input, output int64) {
	s.mu.Lock()
	s.usageIn, s.usageOut = input, output
	s.mu.Unlock()
}

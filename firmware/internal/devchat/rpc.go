package devchat

// 行分隔的 JSON-RPC 2.0（Codex app-server 与 Grok ACP 共用）：一行一条消息。Codex 不带
// "jsonrpc" 字段，读时不要求；写时带上，两边都认。通知与反向请求在读循环里按到达顺序同步交给
// 回调——回调不能阻塞（反向请求的应答用 Reply / ReplyError，写入是加锁的）。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

// maxLine 是单条消息的上限（大文件的工具结果、会话回放都在一行里）。
const maxLine = 64 << 20

// errClosed 是协议通道已断开。
var errClosed = errors.New("协议通道已断开")

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError 是对端答回的 JSON-RPC 错误。
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("%d %s", e.Code, e.Message) }

type rpcConn struct {
	wmu sync.Mutex
	w   io.Writer

	mu      sync.Mutex
	next    int64
	pending map[string]chan rpcMessage
	err     error

	onNotify  func(method string, params json.RawMessage)
	onRequest func(id json.RawMessage, method string, params json.RawMessage)

	done chan struct{}
}

// newRPC 起读循环。onNotify / onRequest 可以为 nil（通知丢弃、反向请求答 -32601）。
func newRPC(r io.Reader, w io.Writer, onNotify func(string, json.RawMessage), onRequest func(json.RawMessage, string, json.RawMessage)) *rpcConn {
	c := &rpcConn{w: w, pending: map[string]chan rpcMessage{}, onNotify: onNotify, onRequest: onRequest, done: make(chan struct{})}
	go c.readLoop(r)
	return c
}

func (c *rpcConn) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var m rpcMessage
		if json.Unmarshal(line, &m) != nil {
			continue // 非 JSON 行（CLI 偶尔往 stdout 打的提示）不是协议消息
		}
		switch {
		case m.Method != "" && len(m.ID) > 0:
			if c.onRequest != nil {
				c.onRequest(m.ID, m.Method, m.Params)
			} else {
				_ = c.ReplyError(m.ID, -32601, "method not found")
			}
		case m.Method != "":
			if c.onNotify != nil {
				c.onNotify(m.Method, m.Params)
			}
		case len(m.ID) > 0:
			c.mu.Lock()
			ch := c.pending[string(m.ID)]
			delete(c.pending, string(m.ID))
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}
	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	c.mu.Lock()
	c.err = err
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
	close(c.done)
}

func (c *rpcConn) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-c.done:
		return errClosed
	default:
	}
	_, err = c.w.Write(b)
	return err
}

// Call 发一个请求并等应答；out 为 nil 时丢弃结果。对端答错误时返回 *RPCError。
func (c *rpcConn) Call(ctx context.Context, method string, params, out any) error {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return errClosed
	}
	c.next++
	id := json.RawMessage(strconv.FormatInt(c.next, 10))
	ch := make(chan rpcMessage, 1)
	c.pending[string(id)] = ch
	c.mu.Unlock()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.mu.Lock()
		delete(c.pending, string(id))
		c.mu.Unlock()
		return err
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, string(id))
		c.mu.Unlock()
		return ctx.Err()
	case m, ok := <-ch:
		if !ok {
			return errClosed
		}
		if m.Error != nil {
			return m.Error
		}
		if out != nil && len(m.Result) > 0 {
			return json.Unmarshal(m.Result, out)
		}
		return nil
	}
}

// Notify 发一条通知。
func (c *rpcConn) Notify(method string, params any) error {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	return c.write(msg)
}

// Reply 应答一个反向请求。
func (c *rpcConn) Reply(id json.RawMessage, result any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

// ReplyError 以错误应答一个反向请求。
func (c *rpcConn) ReplyError(id json.RawMessage, code int, msg string) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

// Done 在读循环结束（stdout EOF / 读错）后关闭。
func (c *rpcConn) Done() <-chan struct{} { return c.done }

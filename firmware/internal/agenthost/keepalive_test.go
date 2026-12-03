package agenthost_test

// Open 出来的长连接在对端静默消失时由 keepalive 断开，健康的连接不受打扰。

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/agenthost/agenthosttest"
	"github.com/llm-net/llm-gate/firmware/internal/logging"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// frozenConn 在 freeze 之后读阻塞、写吞掉——对端静默消失、连 FIN 都没有。
type frozenConn struct {
	net.Conn
	mu     sync.Mutex
	frozen bool
	gate   chan struct{}
}

func (f *frozenConn) freeze() {
	f.mu.Lock()
	f.frozen = true
	f.mu.Unlock()
}

func (f *frozenConn) isFrozen() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.frozen
}

func (f *frozenConn) Read(b []byte) (int, error) {
	n, err := f.Conn.Read(b)
	if f.isFrozen() {
		<-f.gate
		return 0, io.EOF
	}
	return n, err
}

func (f *frozenConn) Write(b []byte) (int, error) {
	if f.isFrozen() {
		return len(b), nil
	}
	return f.Conn.Write(b)
}

func (f *frozenConn) Close() error {
	select {
	case <-f.gate:
	default:
		close(f.gate)
	}
	return f.Conn.Close()
}

func TestKeepAliveDropsSilentPeer(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	srv := agenthosttest.New(t, agenthosttest.Options{Password: testPassword, Username: "admin",
		Command: func(command, _ string) (string, int, bool) { return "", 0, command == "true" }})
	var (
		mu sync.Mutex
		fc *frozenConn
	)
	mgr := agenthost.New(agenthost.Options{
		Store: st, Logger: logging.New(&bytes.Buffer{}, slog.LevelDebug), KeepAlive: 60 * time.Millisecond,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			c, err := srv.Dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			mu.Lock()
			defer mu.Unlock()
			fc = &frozenConn{Conn: c, gate: make(chan struct{})}
			return fc, nil
		},
	})
	ctx := context.Background()
	if _, err := mgr.GenerateCertificate(ctx); err != nil {
		t.Fatal(err)
	}
	h, err := mgr.Enroll(ctx, agenthost.EnrollRequest{Kind: store.AgentHostKindManaged, Address: "10.0.0.7", Port: 22,
		Username: "admin", Password: testPassword})
	if err != nil {
		t.Fatal(err)
	}
	c, err := mgr.Open(ctx, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	mu.Lock()
	opened := fc
	mu.Unlock()
	// 活着的连接：几轮保活之后照常可用。
	time.Sleep(200 * time.Millisecond)
	if _, err := c.Run(ctx, agenthost.RunRequest{Command: "true"}); err != nil {
		t.Fatalf("保活不该打断健康的连接：%v", err)
	}
	opened.freeze()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-opened.gate:
			return
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("对端静默消失之后，保活没有断开连接")
}

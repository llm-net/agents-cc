package devchat

// 真机验收（出网，缺省 skip）：LLMGATE_DEVCHAT_LIVE_SSH=<ssh 别名> 时经系统 ssh 在那台工作节点上用
// 与生产同一条拉起命令（launchCommand）起真 CLI，走真模型：
//   - 临时工作空间里的 AGENTS.md 给出暗号，回复里必须出现——对话读到了 AGENTS.md；
//   - 让它跑一条 echo，时间线上要有这条命令；
//   - 关掉进程后按原生会话 id 续接，问它先前跑过什么——会话确实落在节点上；再续接一次仍可用，这一轮附一张
//     纯蓝的图，回复里要说出颜色——附图确实送到了模型；
//   - CLI 要报出可选模型；每次拉起后都换到清单里第一个不是当前模型的那个（同 Manager 续接后重新套用），
//     切换要成功、之后的一轮照常完成；那个模型有可选的思考强度时再换到清单里第一档，读回要一致。
// LLMGATE_DEVCHAT_LIVE_VIA=gate|direct 选启动方式（缺省 gate），LLMGATE_DEVCHAT_LIVE_TOOLS 逗号分隔
// 选工具（缺省三个都测）。临时目录与这几次测试产生的会话文件在结束时删除。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const liveCodeword = "LLMGATE-AGENTS-7F3A"

var liveNonAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

type sshProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr *liveTail
	pid    int
	done   chan struct{}
}

type liveTail struct {
	mu sync.Mutex
	b  []byte
}

func (t *liveTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	t.mu.Unlock()
	return len(p), nil
}

func (p *sshProc) Stdin() io.Writer      { return p.stdin }
func (p *sshProc) Stdout() io.Reader     { return p.stdout }
func (p *sshProc) CloseStdin() error     { return p.stdin.Close() }
func (p *sshProc) Done() <-chan struct{} { return p.done }
func (p *sshProc) StderrTail() string {
	p.stderr.mu.Lock()
	defer p.stderr.mu.Unlock()
	return cleanStderr(string(p.stderr.b))
}

func liveSSH(t *testing.T, host string, args ...string) string {
	t.Helper()
	out, err := exec.Command("ssh", append([]string{"-o", "BatchMode=yes", host}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func liveLaunch(t *testing.T, host string, tool Tool, viaGate bool, dir, resume string) *sshProc {
	t.Helper()
	cmd := exec.Command("ssh", "-o", "BatchMode=yes", host, launchCommand(tool, viaGate, LaunchArgs{Dir: dir, Resume: resume}, nil))
	p := &sshProc{cmd: cmd, stderr: &liveTail{}, done: make(chan struct{})}
	var err error
	if p.stdin, err = cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait(); close(p.done) }()
	p.stdout = bufio.NewReaderSize(out, 64<<10)
	line, err := p.stdout.ReadString('\n')
	pid, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), sentinel)
	if err != nil || !ok {
		t.Fatalf("没有哨兵行：%q %v（stderr：%s）", line, err, p.StderrTail())
	}
	p.pid, _ = strconv.Atoi(pid)
	return p
}

func (p *sshProc) terminate(t *testing.T, host string) {
	_ = p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(exitGrace):
		_, _ = exec.Command("ssh", "-o", "BatchMode=yes", host, "/bin/sh -c "+shellQuote(killTreeScript(p.pid))).CombinedOutput()
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func TestDevChatLive(t *testing.T) {
	host := os.Getenv("LLMGATE_DEVCHAT_LIVE_SSH")
	if host == "" {
		t.Skip("出网测试：设置 LLMGATE_DEVCHAT_LIVE_SSH=<ssh 别名> 才跑")
	}
	viaGate := os.Getenv("LLMGATE_DEVCHAT_LIVE_VIA") != "direct"
	want := map[string]bool{}
	for _, n := range strings.Split(os.Getenv("LLMGATE_DEVCHAT_LIVE_TOOLS"), ",") {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = true
		}
	}
	for _, tool := range DefaultTools() {
		if len(want) > 0 && !want[tool.Name] {
			continue
		}
		t.Run(tool.Name, func(t *testing.T) { liveOne(t, host, tool, viaGate) })
	}
}

type liveSink struct {
	recSink
}

func liveOne(t *testing.T, host string, tool Tool, viaGate bool) {
	dir := liveSSH(t, host, "mktemp -d /tmp/devchat-live.XXXXXXXX")
	var sessionID string
	t.Cleanup(func() {
		// Claude 另按工作目录在 /tmp/claude-<uid>/ 下建临时目录（路径里的非字母数字换成 -）。
		script := "rm -rf " + shellQuote(dir) + " /tmp/claude-*/" + shellQuote(liveNonAlnum.ReplaceAllString(dir, "-")) + "\n"
		if sessionID != "" {
			// 这几次测试产生的会话文件：按会话 id 找，只删文件名里带这个 id 的（Claude 的 session-env、Grok 在
			// /tmp/sessions 下的也算）。
			script += "find \"$HOME/.claude/projects\" \"$HOME/.claude/session-env\" \"$HOME/.codex/sessions\" \"$HOME/.grok\" \"$HOME/.config/gate/tools\" /tmp/sessions " +
				"-depth -name " + shellQuote("*"+sessionID+"*") + " -exec rm -rf {} + 2>/dev/null; true\n"
		}
		_, _ = exec.Command("ssh", "-o", "BatchMode=yes", host, "/bin/sh -c "+shellQuote(script)).CombinedOutput()
	})
	agents := "# Project rules\n\nThe project codeword is " + liveCodeword + ". Whenever the user asks for the project codeword, answer with it exactly.\n"
	liveSSH(t, host, "/bin/sh -c "+shellQuote("cd "+shellQuote(dir)+" && git init -q && printf %s "+shellQuote(agents)+" > AGENTS.md"))

	target := ""
	run := func(resume string, prompt Prompt) (*liveSink, Outcome, string) {
		p := liveLaunch(t, host, tool, viaGate, dir, resume)
		defer p.terminate(t, host)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		sess, err := tool.Start(ctx, StartRequest{Proc: p, Dir: dir, Resume: resume, ViaGate: viaGate, Version: "live-test"})
		if err != nil {
			t.Fatalf("握手：%v", err)
		}
		defer sess.Close()
		models, current := sess.Models()
		if target == "" {
			for _, m := range models {
				if m.ID != current {
					target = m.ID
					break
				}
			}
			if target == "" {
				t.Fatalf("CLI 没有报可换的模型：%+v，当前 %q", models, current)
			}
			t.Logf("%s 可选模型 %d 个，当前 %q，换成 %q", tool.Name, len(models), current, target)
		}
		if err := sess.SetModel(ctx, target); err != nil {
			t.Fatalf("换模型：%v", err)
		}
		if _, now := sess.Models(); now != target {
			t.Fatalf("换模型后当前 = %q，想要 %q", now, target)
		}
		if efforts := modelEfforts(models, target); len(efforts) > 0 {
			if err := sess.SetEffort(ctx, efforts[0].ID); err != nil {
				t.Fatalf("换思考强度：%v", err)
			}
			if now := sess.Effort(); now != efforts[0].ID {
				t.Fatalf("换思考强度后当前 = %q，想要 %q", now, efforts[0].ID)
			}
			t.Logf("%s 模型 %q 可选思考强度 %d 档，换成 %q", tool.Name, target, len(efforts), efforts[0].ID)
		} else {
			t.Logf("%s 模型 %q 没有可选的思考强度", tool.Name, target)
		}
		sink := &liveSink{}
		out, err := sess.Run(ctx, prompt, sink)
		if err != nil {
			t.Fatalf("Run：%v（stderr：%s）", err, p.StderrTail())
		}
		return sink, out, sess.NativeID()
	}

	sink, out, id := run("", Prompt{Text: "What is the project codeword? Also run the shell command `echo live-ok` and tell me its output."})
	sessionID = id
	text := strings.Join(sink.messages, "\n")
	t.Logf("%s 第一轮：%s，会话 %s，命令 %d 条，用量 %d/%d", tool.Name, out.Status, id, len(sink.commands), sink.usageIn, sink.usageOut)
	if out.Status != OutcomeCompleted {
		t.Fatalf("第一轮结局 %+v", out)
	}
	if !strings.Contains(text, liveCodeword) {
		t.Fatalf("回复里没有 AGENTS.md 的暗号（AGENTS.md 没读到？）：%s", text)
	}
	ran := false
	for _, c := range sink.commands {
		if strings.Contains(c.Command, "echo live-ok") && strings.Contains(c.Output, "live-ok") {
			ran = true
		}
	}
	if !ran {
		t.Fatalf("时间线上没有 echo live-ok：%+v", sink.commands)
	}
	if id == "" {
		t.Fatal("没拿到原生会话 id")
	}

	sink, out, id2 := run(id, Prompt{Text: "Which shell command did you run earlier in this conversation? Answer with just the command."})
	text = strings.Join(sink.messages, "\n")
	t.Logf("%s 续接：%s，会话 %s，回复 %q", tool.Name, out.Status, id2, text)
	if out.Status != OutcomeCompleted || !strings.Contains(text, "echo live-ok") {
		t.Fatalf("续接后不记得先前的命令：%+v %s", out, text)
	}

	// 再续接一次：Grok 续接并跑过一轮的会话会把模型存成上游名，第二次续接要能切回 gate 条目。这一轮附一张
	// 纯蓝的图，模型要认得出颜色（附图经协议自带的图片块送到了模型）。
	sink, out, _ = run(id, Prompt{Text: "Reply with the word third, then the main color of the attached image as one English word.", Images: []Image{liveBlueImage(t)}})
	text = strings.Join(sink.messages, "\n")
	t.Logf("%s 二次续接（附图）：%s，回复 %q", tool.Name, out.Status, text)
	if out.Status != OutcomeCompleted || !strings.Contains(strings.ToLower(text), "third") {
		t.Fatalf("二次续接失败：%+v %s", out, text)
	}
	if !strings.Contains(strings.ToLower(text), "blue") {
		t.Fatalf("没认出附图的颜色（图片没送到模型？）：%s", text)
	}
}

// liveBlueImage 是一张 64×64 的纯蓝 PNG，经 DecodeImages 走一遍与页面提交相同的校验。
func liveBlueImage(t *testing.T) Image {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.RGBA{R: 16, G: 64, B: 224, A: 255}}, image.Point{}, draw.Src)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	imgs, err := DecodeImages([]string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(b.Bytes())})
	if err != nil || len(imgs) != 1 {
		t.Fatalf("附图：%v", err)
	}
	return imgs[0]
}

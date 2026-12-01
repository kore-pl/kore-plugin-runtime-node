//go:build linux

// 真实故障套件的公共夹具：环境门控、skip 原文打印、真实方法调用与残留断言。
//
// 四类真实注入——真实子进程 SIGKILL、真实内核 ENOSPC、真实 cgroup OOM、真实慢上游
// 超时——都由 KORE_REAL_FAULT=1 门控：未开启时 `go test ./tests/fault/...` 只跑
// faultExecutor 注入的协议映射用例，真实用例打印 skip 原因（含可复现命令）后跳过。
// skip 不是通过；真实注入由 `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...`
// 单独验收。
package fault

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-runtime-node/internal/nodeop"
)

const (
	// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
	realFaultGate = "KORE_REAL_FAULT"

	// realCallBudget 是注入故障后等待方法收敛的上限：故障方法必须返回，不能挂住。
	// ext 预算（120s）超时用例用 awaitFaultCallBudget 单独给预算。
	realCallBudget = 30 * time.Second

	// realReadyTimeout 是等待替身把自身 PID 写入文件的上限。
	realReadyTimeout = 10 * time.Second
)

// requireRealFault 检查门控；未开启时 skip 并打印原因。
// 原因用 fmt.Printf 主动打印：不加 -v 的 `go test` 不显示 Skip 消息，门控跳过必须在
// 默认输出里可见——否则「静默跳过」和「真的通过」在日志上无法区分。
func requireRealFault(t *testing.T) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例；当前 %s=%q（默认 go test 不碰真实子进程/内核 ENOSPC/cgroup OOM/生产超时预算）",
		realFaultGate, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipRealFault 打印 skip 原因（含复现命令与原始输出）并跳过当前用例。
func skipRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// requireBin 返回 PATH 中的可执行文件绝对路径；缺失时 skip 并打印复现命令。
func requireBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// writeExecutable 写一个 0755 的可执行脚本文件，返回其绝对路径。
func writeExecutable(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写入可执行替身脚本 %s 失败：%v", path, err)
	}
	return path
}

// faultOutcome 是一次真实方法调用的可观察结果：是否返回结果体、协议错误码与可读消息。
type faultOutcome struct {
	hasResult bool
	code      string
	message   string
}

// callPluginMethod 走生产 Call（exec=nil → 生产 Runtime / realExtManager）执行一次
// 方法调用并压成 faultOutcome；调用方不得在 goroutine 里触碰 t（t.TempDir 等）。
func callPluginMethod(method string, params json.RawMessage, stateRoot string) faultOutcome {
	result, perr := nodeop.Call(method, params, stateRoot, nil)
	if perr != nil {
		return faultOutcome{hasResult: result != nil, code: perr.Code, message: perr.Message}
	}
	return faultOutcome{hasResult: result != nil, code: "", message: ""}
}

// runFaultCall 在 goroutine 里执行一次真实方法调用；调用方先把真实子进程跑起来、
// 注入故障，再收结果。
func runFaultCall(fn func() faultOutcome) <-chan faultOutcome {
	out := make(chan faultOutcome, 1)
	go func() {
		out <- fn()
	}()
	return out
}

// awaitFaultCall 在默认预算内收结果；超时即失败（故障方法必须收敛，不能挂住）。
func awaitFaultCall(t *testing.T, out <-chan faultOutcome) faultOutcome {
	t.Helper()
	return awaitFaultCallBudget(t, out, realCallBudget)
}

// awaitFaultCallBudget 在给定预算内收结果；慢上游用例用生产预算 + 余量。
func awaitFaultCallBudget(t *testing.T, out <-chan faultOutcome, budget time.Duration) faultOutcome {
	t.Helper()
	select {
	case outcome := <-out:
		return outcome
	case <-time.After(budget):
		t.Fatalf("真实故障注入后方法 %s 内未返回（挂住）", budget)
		return faultOutcome{}
	}
}

// requireReadableFailure 断言「失败但可读、绝不静默成功」：
// 不得返回结果体、必须有协议错误码、message 非空且含指定片段。
func requireReadableFailure(t *testing.T, outcome faultOutcome, wantCode string, wantMessage ...string) {
	t.Helper()
	if outcome.code == "" {
		t.Fatalf("真实故障注入后方法返回成功（静默成功），结果体存在=%v（%s）", outcome.hasResult, outcome.message)
	}
	if outcome.hasResult {
		t.Fatalf("失败时不得返回结果体：code=%q message=%q", outcome.code, outcome.message)
	}
	if outcome.code != wantCode {
		t.Fatalf("错误码 = %q，期望 %q（message=%q）", outcome.code, wantCode, outcome.message)
	}
	if strings.TrimSpace(outcome.message) == "" {
		t.Fatalf("错误码 %q 带空 message：错误不可读", outcome.code)
	}
	for _, want := range wantMessage {
		if !strings.Contains(outcome.message, want) {
			t.Fatalf("错误信息 %q 未含 %q", outcome.message, want)
		}
	}
}

// requireFastReturn 断言故障方法立即收敛：真实注入（SIGKILL / OOM / ENOSPC）不应
// 落到超时分支——超时文案出现或耗时逼近生产预算都说明注入没生效。
func requireFastReturn(t *testing.T, elapsed time.Duration, budget time.Duration, outcome faultOutcome) {
	t.Helper()
	if elapsed > budget {
		t.Fatalf("真实故障注入后方法耗时 %s，超过 %s（疑似落到超时分支）", elapsed.Round(time.Millisecond), budget)
	}
	if strings.Contains(outcome.message, "超时") {
		t.Fatalf("错误落到超时分支，说明注入的故障没有生效：%q", outcome.message)
	}
}

// requireTimeoutBudget 断言方法耗时落在生产预算区间：至少 budget-2s（证明生产预算
// 真的等满，不是秒回错误），至多 budget+8s（证明超时后立即收敛，没有额外挂起；
// 上限宽容了调度抖动）。
func requireTimeoutBudget(t *testing.T, elapsed time.Duration, budget time.Duration) {
	t.Helper()
	if elapsed < budget-2*time.Second {
		t.Fatalf("方法耗时 %s，未达生产预算 %s-2s：疑似未走真实生产超时路径", elapsed.Round(time.Millisecond), budget)
	}
	if elapsed > budget+8*time.Second {
		t.Fatalf("方法耗时 %s，超出生产预算 %s+8s：超时后未及时收敛", elapsed.Round(time.Millisecond), budget)
	}
}

// waitPIDFile 等待替身进程把自身 PID 写进文件（真实子进程已 exec 起来的证据）。
func waitPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	pid, err := readPIDFile(path, timeout)
	if err != nil {
		t.Fatalf("等待替身登记 PID 失败：%v", err)
	}
	return pid
}

// readPIDFile 轮询读取 PID 文件，直到超时。
func readPIDFile(path string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			var pid int
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); scanErr == nil && pid > 0 {
				return pid, nil
			}
			lastErr = fmt.Errorf("PID 文件内容非法：%q", string(data))
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("等待 %s 超时（%s）：%v", path, timeout, lastErr)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// alivePID 断言进程仍存活（kill(pid,0) 无 ESRCH）；返回探活结果。
func alivePID(pid int) error {
	return syscall.Kill(pid, 0)
}

// killStandInAfterAlive 等替身登记 PID、先证真（进程活着才谈得上被杀），再从外部
// kill -9；返回被杀的 PID。
func killStandInAfterAlive(t *testing.T, pidPath string) int {
	t.Helper()
	pid := waitPIDFile(t, pidPath, realReadyTimeout)
	if err := alivePID(pid); err != nil {
		t.Fatalf("替身 pid=%d 在注入前已不存在（%v），PID 文件可能是陈旧值", pid, err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 真实子进程 pid=%d 失败：%v", pid, err)
	}
	return pid
}

// requireProcessReaped 断言进程已被生产 runner 的 Wait 回收：kill(pid, 0) 必须报
// ESRCH（进程不存在）；返回 nil 说明进程仍存活，视为未回收。
func requireProcessReaped(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("真实子进程 pid=%d 未被回收（kill(pid,0)=nil，期望 ESRCH）", pid)
	}
}

// errText 把 error 压成一行，nil 时返回 "nil"（skip 证据不丢）。
func errText(err error) string {
	if err == nil {
		return "nil"
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

// lastLine 取多行输出的最后一条非空行（错误里带原文，不刷屏）。
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// readDirNames 返回目录内全部条目名；目录不可读按失败处理（残留断言不能吞错）。
func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录 %s 失败：%v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

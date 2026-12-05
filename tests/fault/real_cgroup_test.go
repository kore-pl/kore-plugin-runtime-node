//go:build linux

// 真实 cgroup 内存软限用例（ext.install 路径）：资源红线是目标，不是斩杀线。
//
// 旧实现用 systemd 瞬时 scope 施加 MemoryMax=32M + MemorySwapMax=0，让生产 ext.install
// 拉起的 npm 替身撞硬限、被内核 OOM SIGKILL，并断言行 137 / oom_kill≥1。这与「被动被
// 杀在任何情况下都不允许」冲突，已整体替换。
//
// 新实现只施加 memory.high 软限（公共基础设施见 cgroup_softlimit_test.go）：
//  1. 在当前进程所属 cgroup 的可写祖先上直接建委派子树（不经 systemd-run），
//     memory.max / memory.swap.max 显式钉在 max——内核没有可执行的斩杀线；
//  2. PATH 缝注入的 npm 包装器先把自己登记进子树，再把软限设为「当前用量 + 4 MiB」
//     后 exec 真实替身（分配并触碰约 8 MiB），保证替身从启动起就在软限内；
//  3. 观测到高水位事件后把软限升到 64 MiB（仍无硬限），让生产 ext.install 正常完成；
//  4. 生产 runtime-node.ext.install 照常执行，断言 high ≥ 1、oom / oom_kill 恒为 0；
//     结果要么成功，要么返回可读错误，绝不静默成功、也绝不靠内核杀进程造故障。
//
// 依赖 cgroup v2 + 已委派 memory 控制器的祖先；环境不具备时 skip 并打印原因。
// 真实注入仍由 KORE_REAL_FAULT=1 门控，单独验收命令：
// `KORE_REAL_FAULT=1 go test -count=1 -run TestRealCgroup ./tests/fault/`
package fault

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	// cgroupSoftHeadroom 是软限余量：替身启动就会越过它，必然触发高水位节流，
	// 但 memory.high 不会杀进程。
	cgroupSoftHeadroom = 4 << 20
	// cgroupRelaxedHigh 是观测到高水位后放开到的软限：给替身与生产调用足够空间完成，
	// 同时保持「非 max」让后续包装器不再重复收紧。
	cgroupRelaxedHigh = 64 << 20
	// cgroupStandInBytes 是替身分配并触碰的匿名内存：越过 4 MiB 余量，触发节流。
	cgroupStandInBytes = 8 << 20
)

// TestRealCgroupMemoryHighExtInstall 真实 cgroup 内存软限（ext.install 路径）：
// 委派子树内先收紧 memory.high，观测到节流后放开；生产 ext.install 照常执行。
// 断言内核高水位节流真的发生、oom / oom_kill 恒为 0，被包装进程在节流期间存活、
// 结束后被回收，且生产结果要么成功、要么返回可读错误（绝不挂住、绝不落到旧 OOM 语义）。
func TestRealCgroupMemoryHighExtInstall(t *testing.T) {
	requireRealFault(t)
	python3 := requireBin(t, "python3",
		"复现命令 `sh -c 'echo $$ > /sys/fs/cgroup/<delegated>/kore-fault-*/cgroup.procs; "+
			"cur=$(cat /sys/fs/cgroup/<delegated>/kore-fault-*/memory.current); "+
			"echo $((cur + 4194304)) > /sys/fs/cgroup/<delegated>/kore-fault-*/memory.high; "+
			"exec python3 -c \"b=bytearray(8<<20); [b.__setitem__(i, 0x78) for i in range(0, len(b), 4096)]\"'`；"+
			"本机无 python3 时本用例无法拉起分配内存的真实替身")
	cgroupDir := createFaultCgroup(t, "runtime-node")

	wrapperDir := t.TempDir()
	pidPath := filepath.Join(wrapperDir, "npm.pid")
	writeNpmSoftLimitWrapper(t, wrapperDir, cgroupDir, pidPath, python3)
	// PATH 缝注入：生产 runExtCommand 解析 npm 时命中包装器 → 进入委派子树。
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	stateRoot := t.TempDir()

	out := runFaultCall(func() faultOutcome {
		return callPluginMethod("runtime-node.ext.install",
			json.RawMessage(extInstallParamsJSON), stateRoot)
	})
	// exec 不换 PID：包装器登记的 PID 就是生产执行面 Wait 的进程。
	pid := waitPIDFile(t, pidPath, realReadyTimeout)

	outcome, events := waitHighThenRelax(t, cgroupDir, pid, out)

	// 内核事实：软限真的触发（节流 / 回收），但没有任何 OOM 斩杀。
	if events.High < 1 {
		t.Fatalf("memory.events high=%d，期望 ≥1（软限未触发，用例没有验证到节流）\n%s",
			events.High, events.raw)
	}
	if events.OOM != 0 || events.OOMKill != 0 {
		t.Fatalf("软限期间出现 OOM 事件（违反资源红线）：oom=%d oom_kill=%d\n%s",
			events.OOM, events.OOMKill, events.raw)
	}

	// 生产结果不得挂住，也不得落到旧 OOM 死亡语义。
	if outcome.code != "" {
		if outcome.hasResult {
			t.Fatalf("失败时不得返回结果体：code=%q message=%q", outcome.code, outcome.message)
		}
		if strings.TrimSpace(outcome.message) == "" {
			t.Fatalf("错误码 %q 带空 message：错误不可读", outcome.code)
		}
		if strings.Contains(outcome.message, "signal: killed") || strings.Contains(outcome.message, "exit status 137") {
			t.Fatalf("软限节流不得演变成内核 OOM 死亡形态：%q", outcome.message)
		}
		t.Logf("软限下 ext.install 返回可读失败 %s：%s", outcome.code, outcome.message)
	} else if !outcome.hasResult {
		t.Fatalf("ext.install 报成功但没有结果体（静默成功）")
	}

	// 子树无残留进程；被包装进程已被生产 runner 回收。
	if !waitCgroupEmpty(cgroupDir, 2*time.Second) {
		t.Fatalf("ext.install 结束后子树仍有残留进程：%v", cgroupPids(cgroupDir))
	}
	requireProcessReaped(t, pid)

	highRaw, _ := os.ReadFile(filepath.Join(cgroupDir, "memory.high"))
	t.Logf("真实软限证据（ext.install）：cgroup=%s memory.max=max memory.swap.max=max memory.high=%s；"+
		"memory.current=%d；high=%d（节流次数）oom=%d oom_kill=%d；替身 pid=%d 节流期间存活、结束后已回收；"+
		"runtime-node.ext.install code=%q message=%q 结果体存在=%v；子树无残留进程",
		cgroupDir, strings.TrimSpace(string(highRaw)), readMemoryCurrent(t, cgroupDir),
		events.High, events.OOM, events.OOMKill, pid, outcome.code, outcome.message, outcome.hasResult)
}

// waitHighThenRelax 在收结果的同时轮询内核高水位事件：一旦观测到就断言被包装进程
// 仍存活，并把软限升到 64 MiB（仍无硬限），再在预算内收取方法结果。这样节流只持续
// 到事件被观测到为止，不会把生产调用长时间卡在回收窗口里；同时用例仍拿到「软限真的
// 触发」的内核证据。
func waitHighThenRelax(t *testing.T, dir string, pid int, out <-chan faultOutcome) (faultOutcome, cgroupEvents) {
	t.Helper()
	deadline := time.Now().Add(realCallBudget)
	released := false
	var events cgroupEvents
	for {
		events = readCgroupEvents(t, dir)
		if !released && events.High >= 1 {
			// 软限节流期间：被包装进程必须仍然存活（节流不是斩杀）。
			requireProcessAlive(t, pid, "软限节流中")
			writeMemoryHigh(t, dir, cgroupRelaxedHigh)
			released = true
		}
		select {
		case outcome := <-out:
			if !released {
				events = readCgroupEvents(t, dir)
				if events.High < 1 {
					t.Fatalf("ext.install 在软限触发前结束：memory.events high=0，用例未验证到节流\n%s", events.raw)
				}
			}
			return outcome, events
		case <-time.After(20 * time.Millisecond):
			if time.Now().After(deadline) {
				relaxMemoryHighToMax(t, dir)
				events = readCgroupEvents(t, dir)
				t.Fatalf("ext.install 在 %s 内未返回（挂住；高水位已观测=%v）\n%s", realCallBudget, released, events.raw)
			}
		}
	}
}

// writeNpmSoftLimitWrapper 把 npm 包成「先进子树、再设软限、最后 exec 真实替身」的入口。
// 生产 runExtCommand 经 PATH 解析 npm，因此不需要改任何生产 argv。替身分配并触碰
// 8 MiB 匿名内存（越过 4 MiB 余量触发节流），打印正常 npm 成功输出后以 0 退出，
// 使生产 ext.install 能继续走完。
func writeNpmSoftLimitWrapper(t *testing.T, dir, cgroupDir, pidPath, python3 string) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$$" > %s
printf '%%s\n' "$$" > %s
if [ "$(cat %s)" = "max" ]; then
  cur=$(cat %s)
  echo $((cur + %d)) > %s
fi
exec %s -c 'import time
buf = bytearray(%d)
for i in range(0, len(buf), 4096):
    buf[i] = 0x78
print("added 1 package in 0.6s")
time.sleep(0.6)'
`, quoteShellArg(filepath.Join(cgroupDir, "cgroup.procs")),
		quoteShellArg(pidPath),
		quoteShellArg(filepath.Join(cgroupDir, "memory.high")),
		quoteShellArg(filepath.Join(cgroupDir, "memory.current")),
		cgroupSoftHeadroom,
		quoteShellArg(filepath.Join(cgroupDir, "memory.high")),
		quoteShellArg(python3),
		cgroupStandInBytes)
	return writeExecutable(t, filepath.Join(dir, "npm"), body)
}

// quoteShellArg 把路径单引号转义，嵌入 sh 命令时保持字面量。
func quoteShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

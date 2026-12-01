//go:build linux

// 真实 cgroup OOM 用例：生产 ext.install 路径拉起的 npm 替身被包进 systemd 用户
// 瞬时 scope（scope 上施加 MemoryMax=32M + MemorySwapMax=0 + OOMPolicy=continue），
// 替身在 scope 内拉起本机真实 node 进程分配 128 MiB 匿名内存，内核 OOM killer 以
// SIGKILL 终止 node（hog 先自升 oom_score_adj=1000 钉死受害者，rphp 先例），替身
// wait 到 137 后把内核取证落盘。断言：
//  1. runtime-node.ext.install 返回可读的 E_INTERNAL，不是静默成功、不是超时；死亡
//     形态双形态（rpy 先例）：node 被杀经替身 wait 传播为 "exit status 137"，或
//     node 死后回收窗口内替身自身被内核 OOM 杀死、exec 链（替身=systemd-run，即 Go
//     直接子进程）传播为 "signal: killed"——两者同源（内核 OOM SIGKILL），任一命中；
//  2. 内核事实可查：scope 内 memory.max=32M、memory.swap.max=0、memory.events
//     oom/oom_kill≥1（形态 B 下 events 取证随替身丢失时，由 systemd 用户 journal 的
//     本 unit 内核 OOM 记录旁证）、被终止的 node 退出状态 137（128+SIGKILL）；
//  3. 瞬时 scope 无残留（单元 not-found、cgroup 目录消失）、scope 主进程已回收。
//
// 真伪口径：被 OOM 终止的是本机真实 node 二进制（nvm 安装）；替身的只是「npm」
// 入口名与包住它的 scope——内核限额、OOM killer、memory.events 全是真实内核行为。
// 替身收尾取证不 fork 外部命令（read/printf builtin 读 events）：node 死后的回收
// 窗口内 scope usage 仍贴着 32M，fork/exec 的页表与匿名内存会再次触发 OOM 把替身
// （取证与 137 传播的载体）一起杀死——2026-12-01 一次性复现 12 跑 6 败实测。
//
// 依赖 systemd 用户管理器（systemd-run --user）与真实 node（内存分配器）；环境
// 不具备时 skip 并打印复现命令与原文——skip 不是通过，真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realCgroupMemoryMax 是瞬时 scope 的内存上限（与任务口径一致）。
	realCgroupMemoryMax = "32M"
	// realCgroupMemoryBytes 是 32M 的字节数，用于核对 scope 内 memory.max 实际生效值。
	realCgroupMemoryBytes = 32 << 20
	// realCgroupHogBytes 是 node 分配的匿名内存总量：远大于 32M 限额，保证触发内核 OOM。
	realCgroupHogBytes = 128 << 20
	// realCgroupHogChunkBytes 是 node 单次分配的块大小（分块推进，RSS 曲线可观测）。
	realCgroupHogChunkBytes = 8 << 20
	// realCgroupKilledStatus 是 shell 观察到的「子进程被 SIGKILL 终止」退出状态（128+9）。
	realCgroupKilledStatus = 137
	// realCgroupSettleBudget 是等待瞬时 scope 回收的上限。
	realCgroupSettleBudget = 5 * time.Second
	// realCgroupReturnBudget 是 OOM 后方法收敛的上限（远小于生产 120s 预算，
	// 超过它说明注入没生效、调用落到了超时分支）。
	realCgroupReturnBudget = 30 * time.Second
)

// cgroupSupport 是 cgroup 用例依赖的用户态命令绝对路径与会话变量（wrapper 显式透传）。
type cgroupSupport struct {
	systemdRun  string
	systemctl   string
	journalCtl  string
	xdgRunDir   string
	dbusAddress string
}

// cgroupEvidence 是替身在 scope 内写下的取证：全部来自 /proc 与 /sys/fs/cgroup。
type cgroupEvidence struct {
	unit          string
	cgroup        string
	pid           int
	memoryMax     string
	memorySwapMax string
	hogPID        int
	hogStatus     int
	oom           int
	oomKill       int
	raw           string
}

// requireCgroupSupport 做真实注入前的环境探测：门控、命令、用户会话变量、cgroup v2，
// 并在一个一次性 scope 上核对 MemoryMax=32M 确实生效。
// 任何一项不满足都 skip 并打印原因与复现命令，不把环境缺失伪装成通过。
func requireCgroupSupport(t *testing.T) cgroupSupport {
	t.Helper()
	requireRealFault(t)
	requireBin(t, "node",
		"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- node -e 'process.stdout.write(Buffer.alloc(128<<20,120).length+\"\\n\")'`；"+
			"本机无 node 时本用例无法注入真实 node 子进程 cgroup OOM")
	support := cgroupSupport{
		systemdRun: requireBin(t, "systemd-run",
			"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- true`"),
		systemctl: requireBin(t, "systemctl",
			"复现命令 `systemctl --user show <unit>.scope -p LoadState`"),
		journalCtl: requireBin(t, "journalctl",
			"复现命令 `journalctl --user -g 'kernel OOM killer killed'`；memory.events 取证在回收窗口形态下随替身丢失时，由本 unit 的 systemd journal 内核 OOM 记录旁证"),
	}

	xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
	dbus := strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	if xdg != "" && dbus == "" {
		// 用户会话总线走标准布局：$XDG_RUNTIME_DIR/bus（systemd 用户管理器默认套接字）。
		dbus = "unix:path=" + filepath.Join(xdg, "bus")
	}
	if xdg == "" || dbus == "" {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：缺少 systemd 用户会话变量（XDG_RUNTIME_DIR=%q，DBUS_SESSION_BUS_ADDRESS=%q）；复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- true`",
			xdg, os.Getenv("DBUS_SESSION_BUS_ADDRESS")))
	}
	support.xdgRunDir = xdg
	support.dbusAddress = dbus

	var stat syscall.Statfs_t
	if err := syscall.Statfs("/sys/fs/cgroup", &stat); err != nil || stat.Type != 0x63677270 {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：/sys/fs/cgroup 不是 cgroup v2（err=%v，type=%#x）；本用例依赖 cgroup v2 的 memory.max 与 memory.events",
			err, stat.Type))
	}

	// 预检：用户管理器可达，且 scope 上内存上限真的落进 cgroup。
	probeUnit := realCgroupUnitName("probe")
	probe := `cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup); cat "/sys/fs/cgroup$cgroup_path/memory.max"`
	out, err := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+probeUnit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue",
		"--", "sh", "-c", probe).CombinedOutput()
	if err != nil {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：systemd-run --user --scope 预检失败（退出 %v；原文：%s）；复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- sh -c 'cat /sys/fs/cgroup$(sed -n \"s/^0:://p\" /proc/self/cgroup)/memory.max'`",
			err, lastLine(string(out))))
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(realCgroupMemoryBytes) {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：瞬时 scope 的 memory.max=%q，期望 %d（限额未生效）；原文：%s",
			got, realCgroupMemoryBytes, lastLine(string(out))))
	}
	return support
}

// realCgroupUnitName 生成唯一的瞬时 scope 名（scope 结束后 systemd 自动卸载）。
func realCgroupUnitName(kind string) string {
	return fmt.Sprintf("kore-fault-runtime-node-%s-%d-%d", kind, os.Getpid(), time.Now().UnixNano())
}

// writeCgroupWrapper 把 systemd-run 包成 npm 替身入口：生产执行路径只认一个可执行
// 文件名，wrapper 负责把用户会话环境显式带进 systemd-run（不依赖生产子进程继承）。
func writeCgroupWrapper(t *testing.T, dir, unit, standIn string, support cgroupSupport) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
export XDG_RUNTIME_DIR='%s'
export DBUS_SESSION_BUS_ADDRESS='%s'
exec '%s' --user --quiet --collect --scope --unit=%s -p MemoryMax=%s -p MemorySwapMax=0 -p OOMPolicy=continue -- '%s'
`, support.xdgRunDir, support.dbusAddress,
		support.systemdRun, unit, realCgroupMemoryMax, standIn)
	return writeExecutable(t, filepath.Join(dir, "npm"), body)
}

// writeCgroupStandIn 写出被 OOM 的 node 的宿主替身：先记录自身 cgroup 与限额
// （证明它在 scope 内），再拉起真实 node——node 先自升 oom_score_adj=1000（非特权
// 进程允许自升，rphp 先例：victim 选择由此钉死；写入失败以 3 退出让断言响亮报出，
// 不静默降级回掷硬币）——分块分配 128 MiB 触发内核 OOM，最后 wait 到 node 退出
// 状态并落盘。收尾取证只用 shell builtin（echo/read/printf），不 fork 外部命令：
// node 死后的回收窗口内 scope usage 仍贴着 32M，fork 的页表与匿名内存会再次触发
// OOM 把替身连同取证一起杀死（2026-12-01 复现实测）。生产执行路径看到的必须是
// 一次失败。
func writeCgroupStandIn(t *testing.T, dir, unit, evidence string) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup)
memory_max=$(cat "/sys/fs/cgroup$cgroup_path/memory.max" 2>/dev/null)
memory_swap_max=$(cat "/sys/fs/cgroup$cgroup_path/memory.swap.max" 2>/dev/null)
{
  echo "unit=%s"
  echo "cgroup=$cgroup_path"
  echo "pid=$$"
  echo "memory.max=$memory_max"
  echo "memory.swap.max=$memory_swap_max"
} >> '%s'
node -e 'try{require("fs").writeFileSync("/proc/self/oom_score_adj","1000")}catch(e){process.exit(3)}; var chunks = []; (function hog() { chunks.push(Buffer.alloc(%d, 0x78)); if (chunks.length < %d) { setTimeout(hog, 5); } })()' &
hog_pid=$!
echo "hog_pid=$hog_pid" >> '%s'
wait "$hog_pid"
hog_status=$?
{
  echo "hog_status=$hog_status"
  echo "events:"
  while IFS= read -r evline; do printf '%%s\n' "$evline"; done < "/sys/fs/cgroup$cgroup_path/memory.events" 2>/dev/null
} >> '%s'
exit "$hog_status"
`, unit, evidence,
		realCgroupHogChunkBytes, realCgroupHogBytes/realCgroupHogChunkBytes,
		evidence, evidence)
	return writeExecutable(t, filepath.Join(dir, "npm-oom-standin.sh"), body)
}

// readCgroupEvidence 解析替身落盘的取证文件；缺字段保留零值，由断言报出。
func readCgroupEvidence(t *testing.T, path string) cgroupEvidence {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 cgroup 取证文件失败（替身未在 scope 内启动？）：%v", err)
	}
	evidence := cgroupEvidence{raw: string(data)}
	for _, line := range strings.Split(evidence.raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok {
			switch key {
			case "unit":
				evidence.unit = value
			case "cgroup":
				evidence.cgroup = value
			case "pid":
				evidence.pid = atoiOrZero(value)
			case "memory.max":
				evidence.memoryMax = value
			case "memory.swap.max":
				evidence.memorySwapMax = value
			case "hog_pid":
				evidence.hogPID = atoiOrZero(value)
			case "hog_status":
				evidence.hogStatus = atoiOrZero(value)
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "oom":
			evidence.oom = atoiOrZero(fields[1])
		case "oom_kill":
			evidence.oomKill = atoiOrZero(fields[1])
		}
	}
	return evidence
}

// atoiOrZero 解析失败时返回 0，让断言给出原始取证而不是解析崩溃。
func atoiOrZero(raw string) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	return value
}

// journalOOMKillForUnit 查 systemd 用户实例 journal：本 unit 是否出现内核 OOM killer
// 记录（systemd 对发生 OOM 的单元记录 "The kernel OOM killer killed some processes
// in this unit."）。unit 名含 pid+纳秒时间戳全局唯一，无需时间窗。作为形态 B 下
// memory.events 取证随替身丢失时的内核事实旁证（round21-final-gate §4.2 同款取证）。
func journalOOMKillForUnit(t *testing.T, journalCtl, unit string) bool {
	t.Helper()
	out, err := exec.Command(journalCtl, "--user", "--quiet", "--no-pager",
		"--output=cat", "-g", "kernel OOM killer killed").CombinedOutput()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), unit)
}

// assertCgroupOOM 断言内核事实，而不是只看 Go 侧错误文案：
// scope 限额生效、node 确实被 SIGKILL、memory.events 记录了 OOM、scope 主进程已回收。
func assertCgroupOOM(t *testing.T, evidence cgroupEvidence, unit, journalCtl string) {
	t.Helper()
	if evidence.unit != unit {
		t.Fatalf("取证 unit=%q，期望 %q（替身跑在了别的 scope）；取证：\n%s", evidence.unit, unit, evidence.raw)
	}
	if !strings.Contains(evidence.cgroup, unit) {
		t.Fatalf("替身 cgroup=%q 不含 unit %q（不在目标 scope 内）；取证：\n%s", evidence.cgroup, unit, evidence.raw)
	}
	if want := strconv.Itoa(realCgroupMemoryBytes); evidence.memoryMax != want {
		t.Fatalf("scope 内 memory.max=%q，期望 %q（限额未生效，OOM 断言不成立）；取证：\n%s",
			evidence.memoryMax, want, evidence.raw)
	}
	if evidence.memorySwapMax != "0" {
		t.Fatalf("scope 内 memory.swap.max=%q，期望 \"0\"（swap 未禁用时匿名内存被换出，不会 OOM）；取证：\n%s",
			evidence.memorySwapMax, evidence.raw)
	}
	if evidence.pid <= 0 || evidence.hogPID <= 0 {
		t.Fatalf("取证缺少有效 pid（pid=%d，hog_pid=%d）；取证：\n%s", evidence.pid, evidence.hogPID, evidence.raw)
	}
	if evidence.hogStatus != realCgroupKilledStatus {
		t.Fatalf("scope 内被终止的 node 退出状态=%d，期望 %d（128+SIGKILL=9）；取证：\n%s",
			evidence.hogStatus, realCgroupKilledStatus, evidence.raw)
	}
	if evidence.oom < 1 || evidence.oomKill < 1 {
		// 形态 B 兜底：替身在 node 死后的回收窗口内被内核 OOM 杀死时，收尾的
		// memory.events 读取随替身一起丢失。内核事实改由两路同源证据旁证：
		// ① systemd 用户 journal 的本 unit 内核 OOM 记录；② 替身在 wait 返回后
		// 已落盘的 hog_status=137（node 被内核 SIGKILL 的直接观测）。
		// 两者缺一即失败——OOM 物理事实的断言语义不放宽。
		if evidence.hogStatus == realCgroupKilledStatus && journalOOMKillForUnit(t, journalCtl, unit) {
			t.Logf("memory.events 取证随替身丢失（回收窗口形态），journal 旁证命中本 unit 内核 OOM")
		} else {
			t.Fatalf("memory.events oom=%d oom_kill=%d，期望均 ≥1（内核 OOM 未发生，或取证丢失且 journal 无本 unit 的内核 OOM 记录）；取证：\n%s",
				evidence.oom, evidence.oomKill, evidence.raw)
		}
	}
	if err := alivePID(evidence.pid); err == nil {
		t.Fatalf("scope 主进程 pid=%d 未被回收（kill(pid,0)=nil，期望 ESRCH）", evidence.pid)
	}
}

// assertCgroupScopeGone 断言瞬时 scope 无残留：单元 LoadState=not-found、不在
// list-units --all 里、cgroup 目录已消失；三者任一不满足都算残留。
func assertCgroupScopeGone(t *testing.T, systemctl, unit, cgroupPath string) {
	t.Helper()
	deadline := time.Now().Add(realCgroupSettleBudget)
	var loadState, cgroupStat string
	for {
		loadState = systemctlValue(t, systemctl, unit+".scope", "LoadState")
		_, statErr := os.Stat("/sys/fs/cgroup" + cgroupPath)
		cgroupStat = fmt.Sprint(statErr)
		if loadState == "not-found" && os.IsNotExist(statErr) {
			out, err := exec.Command(systemctl, "--user", "--no-pager", "--no-legend",
				"list-units", "--all", "--type=scope").CombinedOutput()
			if err != nil {
				t.Fatalf("枚举用户 scope 失败：%v（原文：%s）", err, lastLine(string(out)))
			}
			if !strings.Contains(string(out), unit) {
				return
			}
			loadState = "listed"
		}
		if time.Now().After(deadline) {
			t.Fatalf("瞬时 scope 残留：%s.scope LoadState=%s，cgroup 目录 %s stat=%s（期望 not-found 且目录不存在）",
				unit, loadState, "/sys/fs/cgroup"+cgroupPath, cgroupStat)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// systemctlValue 读取 systemd 单元属性（单元不存在时返回 not-found，不报错）。
func systemctlValue(t *testing.T, systemctl, unit, property string) string {
	t.Helper()
	out, err := exec.Command(systemctl, "--user", "show", unit,
		"--property", property, "--value").Output()
	if err != nil {
		t.Fatalf("systemctl --user show %s --property %s 失败：%v", unit, property, err)
	}
	return strings.TrimSpace(string(out))
}

// TestRealCgroupOOMExtNodeReadableFailure 真实 cgroup OOM（ext.install 路径）：
// 生产执行面拉起的 npm 替身在 MemoryMax=32M 瞬时 scope 内被内核 OOM 杀死真实 node →
// runtime-node.ext.install 返回可读 E_INTERNAL，内核取证与 scope 清理可核对。
func TestRealCgroupOOMExtNodeReadableFailure(t *testing.T) {
	support := requireCgroupSupport(t)
	scriptDir := t.TempDir()
	unit := realCgroupUnitName("ext-node")
	evidencePath := filepath.Join(t.TempDir(), "evidence-oom.txt")
	standIn := writeCgroupStandIn(t, scriptDir, unit, evidencePath)
	writeCgroupWrapper(t, scriptDir, unit, standIn, support)
	t.Cleanup(func() { _ = exec.Command(support.systemctl, "--user", "reset-failed", unit+".scope").Run() })
	t.Setenv("PATH", scriptDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	stateRoot := t.TempDir()

	started := time.Now()
	out := runFaultCall(func() faultOutcome {
		return callPluginMethod("runtime-node.ext.install",
			json.RawMessage(extInstallParamsJSON), stateRoot)
	})
	outcome := awaitFaultCall(t, out)
	elapsed := time.Since(started)

	requireReadableFailure(t, outcome, pluginapi.E_INTERNAL, "npm")
	// 死亡形态双形态断言（rpy 先例；round21-final-gate §4.2 取证）：内核 OOM 每轮
	// 真实发生，变的是死亡形态传播——
	//   形态 A：node 被杀 → 替身 wait 得 137 → exec 链 exit 137 → "exit status 137"；
	//   形态 B：node 死后回收窗口内替身自身被内核 OOM SIGKILL → exec 链即 Go 直接
	//           子进程 → "signal: killed"。
	// 两者同源（内核 OOM SIGKILL），任一命中即过；hog 已自升 oom_score_adj=1000
	// 钉死 OOM#1 受害者（rphp 先例），双形态保留为兜底。静默成功/超时分支的排除
	// 由 requireReadableFailure + requireFastReturn 保持，不放宽。
	if !strings.Contains(outcome.message, "signal: killed") &&
		!strings.Contains(outcome.message, strconv.Itoa(realCgroupKilledStatus)) {
		t.Fatalf("错误信息 %q 未含 %q 或 %q（死亡形态既非 exit 137 亦非 signal: killed，传播链异常）",
			outcome.message, strconv.Itoa(realCgroupKilledStatus), "signal: killed")
	}
	requireFastReturn(t, elapsed, realCgroupReturnBudget, outcome)

	evidence := readCgroupEvidence(t, evidencePath)
	assertCgroupOOM(t, evidence, unit, support.journalCtl)
	assertCgroupScopeGone(t, support.systemctl, unit, evidence.cgroup)

	t.Logf("真实 cgroup OOM 证据（ext.install）：scope=%s memory.max=%s memory.swap.max=%s；"+
		"被 OOM 的真实 node pid=%d（退出状态 %d，memory.events oom=%d oom_kill=%d）；"+
		"runtime-node.ext.install 返回 %s（%q）；结果体为空；scope 无残留；耗时 %s",
		evidence.cgroup, evidence.memoryMax, evidence.memorySwapMax,
		evidence.hogPID, evidence.hogStatus, evidence.oom, evidence.oomKill,
		outcome.code, outcome.message, elapsed.Round(time.Millisecond))
}

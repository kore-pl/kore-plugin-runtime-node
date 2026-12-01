//go:build linux

// 真实 SIGKILL 用例：生产 ext.install 路径（runExtCommand → exec.CommandContext）
// 真实拉起 PATH 上的 npm 替身；替身登记自身 PID 后 exec 本机真实 node 二进制常驻
// 循环——生产执行面 Wait 的这个 PID 就是真实 node 子进程（exec 不换 PID），测试
// 从外部 kill -9（等价于运维强杀 / 内核 OOM 终止）。断言：
//  1. runtime-node.ext.install 返回可读的 E_INTERNAL（生产 classify 对真实子进程
//     信号死亡的映射），不是静默成功、不是超时；
//  2. 结果体为空（失败不返回半截安装结果）；
//  3. 生产 runner 已 Wait 回收该 PID（kill(pid,0) 报 ESRCH）。
//
// 真伪口径：被 kill -9 的进程是本机真实 node 二进制（`exec node` 解析 PATH 上的
// nvm 安装）；替身的只是「npm」这个入口名——生产代码固定 argv 执行 npm，测试把
// npm 指向替身脚本，node 本体不打折。若本机无 node，用例 skip 并打印原因。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// npmNodeWaitToBeKilled 是 npm 替身：登记自身 PID 后 exec 真实 node 常驻循环，
// 等待外部 kill -9。生产 runExtCommand 启动并 Wait 的就是这个 PID。
const npmNodeWaitToBeKilled = `#!/bin/sh
printf '%s\n' "$$" > "$(dirname "$0")/npm.pid"
echo "替身 npm 已启动（exec 真实 node 常驻循环），等待 SIGKILL" >&2
exec node -e 'setInterval(function () {}, 1000)'
`

// installNpmStandIn 把 npm 替身放进临时目录并置顶 PATH（生产 exec.Command 按 PATH
// 解析 npm）；返回替身自写的 PID 文件路径。
func installNpmStandIn(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	writeExecutable(t, filepath.Join(dir, "npm"), body)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return filepath.Join(dir, "npm.pid")
}

// extInstallParamsJSON 是一次最小合法 ext.install 入参（包名过白名单即可，替身不读它）。
const extInstallParamsJSON = `{"packages":["chalk"]}`

// TestRealKill9ExtNpmNodeReadableFailure 真实 SIGKILL（ext.install 路径）：
// 生产执行面拉起的真实 node 子进程被外部 kill -9 → E_INTERNAL + signal 原文，
// 无结果体，PID 已回收，不落超时分支。
func TestRealKill9ExtNpmNodeReadableFailure(t *testing.T) {
	requireRealFault(t)
	requireBin(t, "node",
		"复现命令 `sh -c 'printf \"%s\\n\" \"$0\" > npm.pid; exec node -e \"setInterval(function(){},1000)\"'` + `kill -9 <pid>`；"+
			"本机无 node 时本用例无法注入真实 node 子进程信号死亡")
	pidPath := installNpmStandIn(t, npmNodeWaitToBeKilled)
	stateRoot := t.TempDir()

	started := time.Now()
	out := runFaultCall(func() faultOutcome {
		return callPluginMethod("runtime-node.ext.install",
			json.RawMessage(extInstallParamsJSON), stateRoot)
	})
	pid := killStandInAfterAlive(t, pidPath)
	outcome := awaitFaultCall(t, out)
	elapsed := time.Since(started)

	requireReadableFailure(t, outcome, pluginapi.E_INTERNAL, "npm", "signal: killed")
	requireFastReturn(t, elapsed, 5*time.Second, outcome)
	requireProcessReaped(t, pid)

	t.Logf("真实 SIGKILL 证据（ext.install）：生产 runExtCommand 拉起真实 node 子进程 pid=%d "+
		"并 kill -9；runtime-node.ext.install 返回 %s（%q）；结果体为空；kill(pid,0)=ESRCH；耗时 %s",
		pid, outcome.code, outcome.message, elapsed.Round(time.Millisecond))
}

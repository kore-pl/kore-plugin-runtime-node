//go:build linux

// 真实超时用例：生产 ext.install 路径真实拉起慢 npm 替身——替身 exec 本机真实 node
// 常驻循环，存活远超生产预算（nodeop.ExtCommandTimeout = 120s，本卡不缩预算、
// 不改生产代码，真跑直接等生产预算）。生产 runExtCommand 的 context.WithTimeout
// 在预算到期时对该 PID 真实发 SIGKILL 并 Wait 回收。断言：
//  1. runtime-node.ext.install 在预算内返回可读的 E_UPSTREAM 超时文案
//     （「调用超时: 扩展命令超时」——真实路径产出 ErrExtTimeout 文案，与
//     faultExecutor 合成注入的「执行面故障」文案可区分，即真伪判别）；
//  2. 结果体为空（超时前不返回半截安装结果）；
//  3. 耗时落在生产预算区间（预算-2s ~ 预算+8s，证明预算真的等满且超时立即收敛）；
//  4. 生产 runner 已 Wait 回收该 PID。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收（本用例真跑约 120s，
// 是四类里唯一受生产 120s 预算约束的用例）。
package fault

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-runtime-node/internal/nodeop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// npmNodeSlowForever 是慢上游 npm 替身：登记自身 PID 后 exec 真实 node 常驻循环
// （存活无上限，远超生产 120s 预算）。生产超时由 exec.CommandContext 在预算到期时
// 对该 PID 发 SIGKILL 终止；exec 不换 PID，被杀的仍是真实 node 子进程。
const npmNodeSlowForever = `#!/bin/sh
printf '%s\n' "$$" > "$(dirname "$0")/npm.pid"
echo "替身 npm 已启动（exec 真实 node 慢上游），等待生产预算超时" >&2
exec node -e 'setInterval(function () {}, 1000)'
`

// TestRealTimeoutExtNpmProductionBudget 真实慢上游（ext.install 路径）：
// 慢 node 子进程超过生产 ExtCommandTimeout 预算 → E_UPSTREAM「调用超时: 扩展命令超时」，
// 无结果体，耗时落在预算区间，子进程被生产超时杀死并回收。
func TestRealTimeoutExtNpmProductionBudget(t *testing.T) {
	requireRealFault(t)
	requireBin(t, "node",
		"复现命令 `sh -c 'printf \"%s\\n\" \"$$\" > npm.pid; exec node -e \"setInterval(function(){},1000)\"'`"+
			"（生产 ExtCommandTimeout=120s 预算到期后由 exec.CommandContext 终止）")
	pidPath := installNpmStandIn(t, npmNodeSlowForever)
	stateRoot := t.TempDir()

	started := time.Now()
	out := runFaultCall(func() faultOutcome {
		return callPluginMethod("runtime-node.ext.install",
			json.RawMessage(extInstallParamsJSON), stateRoot)
	})
	pid := waitPIDFile(t, pidPath, realReadyTimeout)
	if err := alivePID(pid); err != nil {
		t.Fatalf("慢上游替身 pid=%d 刚登记即不可探活（%v），PID 文件可能是陈旧值", pid, err)
	}
	outcome := awaitFaultCallBudget(t, out, nodeop.ExtCommandTimeout+realCallBudget)
	elapsed := time.Since(started)

	requireReadableFailure(t, outcome, pluginapi.E_UPSTREAM, "调用超时", "扩展命令超时")
	requireTimeoutBudget(t, elapsed, nodeop.ExtCommandTimeout)
	requireProcessReaped(t, pid)

	t.Logf("真实超时证据（ext.install）：真实 node 子进程 pid=%d 存活超过生产预算 %s，"+
		"由生产 context.WithTimeout SIGKILL 终止；runtime-node.ext.install 返回 %s（%q）；"+
		"结果体为空；kill(pid,0)=ESRCH；耗时 %s",
		pid, nodeop.ExtCommandTimeout, outcome.code, outcome.message, elapsed.Round(time.Millisecond))
}

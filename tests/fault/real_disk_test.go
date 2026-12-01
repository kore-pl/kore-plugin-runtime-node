//go:build linux

// 真实 ENOSPC 用例：把插件状态目录放到 64 KiB tmpfs 上并填满，让内核对生产状态写
// 路径返回 ENOSPC。
//
// runtime-node 的 stdout 捕获是进程内 bytes.Buffer / strings.Builder（runtime.go
// osRunner / ext.go runExtCommand），磁盘满打不到 stdout；真正落盘的生产写面是
// stateRoot 下的状态文件——runtime-node.use 的钉住记录 writePin → writeFileAtomic
// （先写 <pin>.tmp 再 rename）。本用例用真实内核 ENOSPC 验证这条状态写路径：
//  1. runtime-node.use 返回可读的 E_INTERNAL（「保存默认版本失败: …」+ 内核 errno
//     原文 no space left on device），不是静默成功、不是超时；
//  2. 无半写：钉住文件 default-version.json 不得存在（rename 未发生，读者永远看不到
//     半截钉住状态）；.tmp 残留若有必须 0 字节。
//
// 挂 64 KiB tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行子用例；父进程只做环境探测与结论转述，子进程里的断言全是硬失败（不 skip），
// 避免「子进程 skip、父进程 exit 0」的假通过。门控：KORE_REAL_FAULT=1；默认 skip。
package fault

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-node/internal/nodeop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realENOSPCChildEnv 把「已在 user+mount 命名空间内」与 tmpfs 目录传给复用的测试二进制。
	realENOSPCChildEnv = "KORE_REAL_RN_ENOSPC_STATE_DIR"

	// realENOSPCChildCase 是子用例过滤表达式。
	realENOSPCChildCase = "^TestRealENOSPCStateWritePinReadableFailure$"

	// realENOSPCTmpfsSize 是 tmpfs 容量：放得下目录项与 node 探测，远小于一次填满。
	realENOSPCTmpfsSize = "64k"

	// realENOSPCFloodBytes 是控制组写入的字节数（512 KiB ≫ 64 KiB 限额）。
	realENOSPCFloodBytes = 512 << 10
)

// TestRealENOSPCStateWritePinReadableFailure 真实 ENOSPC（use 状态写）：
// 64 KiB tmpfs 填满后走生产 runtime-node.use 的钉住写 → E_INTERNAL + errno 原文，
// 钉住文件不存在、无半写。
func TestRealENOSPCStateWritePinReadableFailure(t *testing.T) {
	requireRealFault(t)
	if dir := os.Getenv(realENOSPCChildEnv); dir != "" {
		requireENOSPCStateWrite(t, dir)
		return
	}
	runENOSPCInNamespace(t)
}

// runENOSPCInNamespace 在 `unshare -rm` 内挂 64 KiB tmpfs 并复跑指定子用例。
// 环境探测失败（无 user namespace / tmpfs 限额）时 skip 并打印复现命令与原文。
func runENOSPCInNamespace(t *testing.T) {
	t.Helper()
	unshare := requireBin(t, "unshare", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	sh := requireBin(t, "sh", "复现命令 `sh -c 'dd if=/dev/zero of=/dev/full bs=1024 count=1'`")
	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 64 KiB tmpfs 并写 512 KiB，必须拿到内核 ENOSPC。
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=` + strconv.Itoa(realENOSPCFloodBytes>>10) + ` 2>&1
status=$?
rm -f "$1/probe.bin"
exit $status`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	if probeErr == nil || !strings.Contains(string(probeOut), "No space left on device") {
		skipRealFault(t, "不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出："+
			errText(probeErr)+"；原文："+lastLine(string(probeOut))+"）；复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产状态写路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
exec "$2" -test.run="$3" -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary, realENOSPCChildCase)
	cmd.Env = append(os.Environ(), realFaultGate+"=1", realENOSPCChildEnv+"="+dir)
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	if !strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有 ENOSPC 证据标记（skip 不等于通过）：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "真实 ENOSPC 证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
}

// requireENOSPCStateWrite 是命名空间内的子用例：在已挂 64 KiB tmpfs 的状态目录上
// 走生产 runtime-node.use 的真实钉住写路径，断言内核 ENOSPC 被读成可读错误且无半写。
func requireENOSPCStateWrite(t *testing.T, stateDir string) {
	t.Helper()
	totalBytes := requireTmpfsLimit(t, stateDir)

	// 生产 use 必须先探测到至少一个真实 Node 版本（selectVersion 通过后才走到写盘）；
	// 命名空间内 /usr 与 PATH 不变，宿主 node 仍可见。探测不到就硬失败，不允许 skip。
	versions, err := nodeop.NewExecutor().Versions()
	if err != nil {
		t.Fatalf("生产 Versions 探测失败（use 的前置）：%v", err)
	}
	if len(versions.Versions) == 0 {
		t.Fatalf("本机探测不到任何 Node 安装，runtime-node.use 无法走到真实状态写路径；" +
			"请先安装 Node 后复跑（复现命令 `KORE_REAL_FAULT=1 go test -count=1 -v ./tests/fault/...`）")
	}
	version := versions.Versions[0].Version

	// 把 tmpfs 填到 0 可用：钉住记录 + .tmp 的任何写入都必然 ENOSPC。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(stateDir, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", stateDir, err)
	}
	freeBytes := int64(stat.Bavail) * int64(stat.Bsize)
	if err := os.WriteFile(filepath.Join(stateDir, "ballast.bin"), make([]byte, freeBytes), 0o600); err != nil && !strings.Contains(strings.ToLower(err.Error()), "no space left") {
		t.Fatalf("预填 tmpfs 失败（构造 ENOSPC 场景）：free=%d err=%v", freeBytes, err)
	}
	// 填满后剩余空间必须不足一个 tmpfs 页（4 KiB），否则钉住写入可能成功、场景失效。
	if err := syscall.Statfs(stateDir, &stat); err != nil {
		t.Fatalf("二次 statfs %s 失败：%v", stateDir, err)
	}
	if remain := int64(stat.Bavail) * int64(stat.Bsize); remain >= 4096 {
		t.Fatalf("预填后 tmpfs 剩余 %d 字节（≥4 KiB），ENOSPC 场景构造失败", remain)
	}

	outcome := callPluginMethod("runtime-node.use",
		json.RawMessage(`{"version":`+jsonString(version)+`}`), stateDir)
	requireReadableFailure(t, outcome, pluginapi.E_INTERNAL, "保存默认版本失败", "no space left on device")
	if strings.Contains(outcome.message, "超时") {
		t.Fatalf("ENOSPC 场景落到超时分支（写失败应当立即返回）：%q", outcome.message)
	}

	// 无半写：rename 未发生，钉住文件必须不存在；.tmp 残留若有必须 0 字节（ENOSPC
	// 在首块写入前触发），不能携带半截 JSON。
	pinPath := filepath.Join(stateDir, nodeop.PinFileName)
	if _, statErr := os.Stat(pinPath); !os.IsNotExist(statErr) {
		t.Fatalf("状态写失败后钉住文件仍然存在（rename 不该发生却发生了）：stat err=%v", statErr)
	}
	tmpResidue := 0
	if data, readErr := os.ReadFile(pinPath + ".tmp"); readErr == nil {
		tmpResidue = len(data)
		if len(data) != 0 {
			t.Fatalf("钉住临时文件残留非零字节（半写风险）：%d 字节", len(data))
		}
	}

	t.Logf("真实 ENOSPC 证据（状态写）：tmpfs 容量 %d 字节；填满后剩余 0 字节；"+
		"runtime-node.use(版本 %s) 返回 %s（%q）；钉住文件不存在；.tmp 残留 %d 字节",
		totalBytes, version, outcome.code, outcome.message, tmpResidue)
}

// requireTmpfsLimit 断言目录确实是 ≤128 KiB 的 tmpfs 限额（不是普通目录）。
func requireTmpfsLimit(t *testing.T, dir string) uint64 {
	t.Helper()
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", dir, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 128<<10 {
		t.Fatalf("目录容量 = %d 字节，期望 ≤128 KiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}
	return totalBytes
}

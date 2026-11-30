package boundary

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-node/internal/nodeop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 权限不足 / 特权通道拒绝（判据① 第 3 类）。
//
// runtime-node 的特权面不是"执行任意命令"，而是三处**受限写 + 进程操作**：
//  1. 目录白名单：projects / doctor 的 root 只允许 /var/www、/opt、/home 与插件状态目录，
//     且做词法 + 真实路径（EvalSymlinks）双层校验，挡住 ../../etc 与软链逃逸；
//  2. 守护配置：入口脚本必须位于「目录」之内，不能 .. 穿越，不能是绝对路径逃逸；
//  3. 隔离扩展：安装前缀固定 <state>/global，软链指到状态目录之外必须拒绝。
//
// 断言口径：拒绝必须发生在**触达执行面之前**（假宿主计数为 0），错误码 E_INVALID，
// 且不落任何状态文件；每条拒绝都配一条"恢复/合法路径成功"的反证，证明不是永远失败。

// TestBoundaryPermissionRootWhitelist 断言越权 root 在执行前被拒，且合法 root 仍可通过。
func TestBoundaryPermissionRootWhitelist(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	cases := []struct {
		name    string
		root    string
		wantMsg string
	}{
		{"绝对路径但不在白名单", "/etc", "不在允许目录内"},
		{"root 家目录", "/root", "不在允许目录内"},
		{"tmp 下的任意目录", "/tmp", "不在允许目录内"},
		{"上级目录穿越", "/home/../etc", ".."},
		{"相对路径", "home/pt", "绝对路径"},
		{"首尾空白", " /home", "首尾空白"},
		{"NUL 空字符", "/home\x00evil", "NUL"},
		{"反斜杠", `/home\user`, "反斜杠"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			host := newFakeHost()
			guard, _, _ := newGuard(stateRoot)
			raw, perr := call(t, host, guard, stateRoot, "runtime-node.projects", fmtRootParams(t, tc.root))
			requireError(t, tc.name, raw, perr, pluginapi.E_INVALID, tc.wantMsg)
			if got := host.count("Projects"); got != 0 {
				t.Fatalf("%s 越权 root 触达了执行面（%d 次）", tc.name, got)
			}
		})
	}

	// doctor 的 root 是可选的，但给了就必须过同一道白名单（不能成为绕过口）。
	host := newFakeHost()
	guard, _, _ := newGuard(stateRoot)
	raw, perr := call(t, host, guard, stateRoot, "runtime-node.doctor", fmtRootParams(t, "/etc"))
	requireError(t, "doctor 越权 root", raw, perr, pluginapi.E_INVALID, "不在允许目录内")
	if got := host.count("Doctor"); got != 0 {
		t.Fatalf("doctor 越权 root 触达了执行面（%d 次）", got)
	}

	// 反证：状态目录自身在白名单内，同一个方法必须成功且把解析后的 root 传给执行面。
	allowed := filepath.Join(stateRoot, "apps", "ok")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatalf("建合法目录失败: %v", err)
	}
	host = newFakeHost()
	guard, _, _ = newGuard(stateRoot)
	raw, perr = call(t, host, guard, stateRoot, "runtime-node.projects", fmtRootParams(t, allowed))
	requireNoError(t, "合法 root 反证", raw, perr)
	real, err := filepath.EvalSymlinks(allowed)
	if err != nil {
		t.Fatalf("解析合法目录失败: %v", err)
	}
	if arg := host.arg("Projects"); arg != real {
		t.Fatalf("执行面收到 root=%q，期望 %q", arg, real)
	}
}

// TestBoundaryPermissionSymlinkEscape 断言软链逃逸在真实路径层被拒，且合法子目录仍可扫描。
func TestBoundaryPermissionSymlinkEscape(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建符号链接需要额外特权，软链逃逸用例在 Linux/macOS 覆盖")
	}
	stateRoot := t.TempDir()
	outside := t.TempDir()
	realDir := filepath.Join(stateRoot, "inside")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("建白名单内目录失败: %v", err)
	}
	link := filepath.Join(stateRoot, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("无法创建符号链接，跳过软链逃逸用例: %v", err)
	}

	host := newFakeHost()
	guard, _, _ := newGuard(stateRoot)
	raw, perr := call(t, host, guard, stateRoot, "runtime-node.projects", fmtRootParams(t, link))
	requireError(t, "软链逃逸", raw, perr, pluginapi.E_INVALID, "允许范围之外")
	if got := host.count("Projects"); got != 0 {
		t.Fatalf("软链逃逸触达了执行面（%d 次）", got)
	}

	// 反证：同一个状态目录下的真实子目录可以通过（拒绝不是"整个目录都不可用"）。
	raw, perr = call(t, host, guard, stateRoot, "runtime-node.projects", fmtRootParams(t, realDir))
	requireNoError(t, "软链逃逸反证", raw, perr)
	if got := host.count("Projects"); got != 1 {
		t.Fatalf("合法目录应触达执行面 1 次，实际 %d", got)
	}
}

// TestBoundaryPermissionScriptEscape 断言入口脚本不能借 .. / 绝对路径逃出应用目录。
func TestBoundaryPermissionScriptEscape(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	guard, io, _ := newGuard(stateRoot)
	dir, script := newAppDir(t, stateRoot, testAppName)

	cases := []struct {
		name    string
		script  string
		wantMsg string
	}{
		{".. 穿越", "../escape.js", ".."},
		{"绝对路径逃逸", "/etc/passwd", "必须位于"},
		{"脚本不存在", "missing.js", "不存在"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			params := formatJSON(t, map[string]string{"name": testAppName, "dir": dir, "script": tc.script})
			raw, perr := call(t, newFakeHost(), guard, stateRoot, "runtime-node.guard.add", params)
			requireError(t, tc.name, raw, perr, pluginapi.E_INVALID, tc.wantMsg)
			if apps, ok := readAppsFile(t, stateRoot); ok && len(apps) != 0 {
				t.Fatalf("%s 被拒却写了注册表: %+v", tc.name, apps)
			}
			if got := io.spawnCount(); got != 0 {
				t.Fatalf("%s 被拒却拉起了进程（%d 次）", tc.name, got)
			}
		})
	}

	// 反证：目录内的普通脚本可以注册，且状态文件不向 other 开放。
	params := formatJSON(t, map[string]string{"name": testAppName, "dir": dir, "script": script})
	raw, perr := call(t, newFakeHost(), guard, stateRoot, "runtime-node.guard.add", params)
	requireNoError(t, "合法脚本反证", raw, perr)
	apps, ok := readAppsFile(t, stateRoot)
	if !ok || len(apps) != 1 || apps[0].Script != filepath.Join(dir, script) {
		t.Fatalf("合法脚本未正确落盘: %+v", apps)
	}
	if runtime.GOOS != "windows" {
		assertNoWorldAccess(t, filepath.Join(stateRoot, nodeop.GuardStateDir))
		assertNoWorldAccess(t, filepath.Join(stateRoot, nodeop.GuardStateDir, nodeop.GuardAppsFile))
	}
	assertNoTempResidue(t, filepath.Join(stateRoot, nodeop.GuardStateDir))
}

// TestBoundaryPermissionExtPrefixEscape 断言隔离扩展前缀的软链逃逸被拒，删除软链后恢复可用。
func TestBoundaryPermissionExtPrefixEscape(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建符号链接需要额外特权，软链逃逸用例在 Linux/macOS 覆盖")
	}
	stateRoot := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(stateRoot, nodeop.DefaultGlobalSubdir)); err != nil {
		t.Skipf("无法创建符号链接，跳过扩展前缀逃逸用例: %v", err)
	}

	host := newFakeHost()
	raw, perr := call(t, host, nil, stateRoot, "runtime-node.ext.install", `{"packages":["chalk"]}`)
	requireError(t, "扩展前缀软链逃逸", raw, perr, pluginapi.E_INVALID, "状态目录之外")
	if calls := host.installCalls(); len(calls) != 0 {
		t.Fatalf("逃逸被拒却触达了扩展管理面: %+v", calls)
	}

	// 反证：删除软链后同一请求成功，且前缀仍固定为 <state>/global。
	if err := os.Remove(filepath.Join(stateRoot, nodeop.DefaultGlobalSubdir)); err != nil {
		t.Fatalf("删除软链失败: %v", err)
	}
	raw, perr = call(t, host, nil, stateRoot, "runtime-node.ext.install", `{"packages":["chalk"]}`)
	requireNoError(t, "删除软链后反证", raw, perr)
	wantPrefix := filepath.Join(stateRoot, nodeop.DefaultGlobalSubdir)
	calls := host.installCalls()
	if len(calls) != 1 || calls[0].prefix != wantPrefix {
		t.Fatalf("扩展安装前缀=%+v，期望 %q", calls, wantPrefix)
	}
}

// TestBoundaryPermissionGuardRemoveRunning 断言运行中的应用不能被删除（避免留下无主进程）。
func TestBoundaryPermissionGuardRemoveRunning(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	guard, io, _ := newGuard(stateRoot)
	dir, script := newAppDir(t, stateRoot, testAppName)
	fixture := &dispatchFixture{root: stateRoot, host: newFakeHost(), guard: guard, io: io, dir: dir, script: script}
	fixture.addApp(t)
	fixture.startApp(t)

	raw, perr := call(t, fixture.host, guard, stateRoot, "runtime-node.guard.remove", `{"name":"`+testAppName+`"}`)
	requireError(t, "运行中删除", raw, perr, pluginapi.E_INVALID, "仍在运行")
	if apps, ok := readAppsFile(t, stateRoot); !ok || len(apps) != 1 {
		t.Fatalf("拒绝删除后注册表应保留 1 条，实际 %+v", apps)
	}
	if got := io.signalCount(); got != 0 {
		t.Fatalf("拒绝删除不应动进程信号，实际发信号 %d 次", got)
	}

	// 反证：先停止再删除即可成功。
	stopParams := formatJSON(t, map[string]any{"names": []string{testAppName}})
	raw, perr = call(t, fixture.host, guard, stateRoot, "runtime-node.guard.stop", stopParams)
	requireNoError(t, "停止应用", raw, perr)
	raw, perr = call(t, fixture.host, guard, stateRoot, "runtime-node.guard.remove", `{"name":"`+testAppName+`"}`)
	requireNoError(t, "停止后删除", raw, perr)
}

// TestBoundaryPermissionUseUnverifiedVersion 断言默认版本钉住只接受已检测到的版本；
// 没有插件状态目录时拒绝写入，而不是退回改宿主 PATH。
func TestBoundaryPermissionUseUnverifiedVersion(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	host := guiHostWithVersions()

	raw, perr := call(t, host, nil, stateRoot, "runtime-node.use", `{"version":"99.9.9"}`)
	requireError(t, "未安装版本", raw, perr, pluginapi.E_INVALID, "未安装")
	if version, ok := readPinFile(t, stateRoot); ok {
		t.Fatalf("未安装版本被拒却写了钉住记录: %s", version)
	}

	// 没有状态目录时必须显式失败（不能"悄悄改成 PATH"）。
	raw, perr = call(t, host, nil, "", "runtime-node.use", `{"version":"`+testVersion+`"}`)
	requireError(t, "缺状态目录", raw, perr, pluginapi.E_INTERNAL, "状态目录")

	// 反证：已安装版本可以钉住，且文件不向 other 开放。
	raw, perr = call(t, host, nil, stateRoot, "runtime-node.use", `{"version":"`+testVersion+`"}`)
	requireNoError(t, "合法版本反证", raw, perr)
	if version, ok := readPinFile(t, stateRoot); !ok || version != testVersion {
		t.Fatalf("钉住记录 version=%q ok=%v", version, ok)
	}
	if runtime.GOOS != "windows" {
		assertNoWorldAccess(t, filepath.Join(stateRoot, nodeop.PinFileName))
	}
	assertNoTempResidue(t, stateRoot)
}

// TestBoundaryPermissionStateRootReadOnly 断言状态目录不可写时返回 E_INTERNAL 且可恢复。
// 非 root 才能用 DAC 权限位造出 EACCES；root 直接 Skip 并说明原因。
func TestBoundaryPermissionStateRootReadOnly(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不适用 POSIX 权限位")
	}
	if os.Geteuid() == 0 {
		t.Skip("root 不受 DAC 权限位约束，chmod 0555 造不出 EACCES；本机需非 root 运行")
	}
	stateRoot := t.TempDir()
	host := guiHostWithVersions()
	if err := os.Chmod(stateRoot, 0o555); err != nil {
		t.Fatalf("chmod 状态目录 0555 失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateRoot, 0o755) })

	raw, perr := call(t, host, nil, stateRoot, "runtime-node.use", `{"version":"`+testVersion+`"}`)
	requireError(t, "只读状态目录", raw, perr, pluginapi.E_INTERNAL, "保存默认版本失败")
	if version, ok := readPinFile(t, stateRoot); ok {
		t.Fatalf("写入失败却出现钉住记录: %s", version)
	}

	// 反证：权限恢复后同一请求成功（不是一次失败永久坏掉）。
	if err := os.Chmod(stateRoot, 0o755); err != nil {
		t.Fatalf("恢复状态目录权限失败: %v", err)
	}
	raw, perr = call(t, host, nil, stateRoot, "runtime-node.use", `{"version":"`+testVersion+`"}`)
	requireNoError(t, "权限恢复反证", raw, perr)
	if version, ok := readPinFile(t, stateRoot); !ok || version != testVersion {
		t.Fatalf("权限恢复后钉住记录 version=%q ok=%v", version, ok)
	}
}

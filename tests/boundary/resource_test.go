package boundary

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-runtime-node/internal/nodeop"
)

// 资源耗尽 / 上限（判据① 第 4 类）。
//
// 覆盖 runtime-node 的四类硬上限，全部按常量断言（不写魔法数字）：
//  1. 日志尾部：单次最多 64 KiB / 500 行，超出时丢弃被截断的首行，绝不全量读入内存；
//  2. 扩展输出：npm 输出 64 KiB 首尾截断并标记 truncated；单次最多 50 个包；
//  3. 项目扫描：package.json 上限 64 KiB、深度 ≤3、目录条目 ≤200，超限写 warning 而不是崩；
//  4. 守护配置：注册应用 ≤32、附加参数 ≤16 个、单参数 ≤256 字符；
//  5. 外部命令：node --version 5s 硬超时——用一个「先输出版本再睡 12 秒」的假 node
//     断言命令被杀掉、版本没被采信（真超时，不是"设了常量"）。

// TestBoundaryResourceGuardLogsTruncation 断言日志尾部按字节/行双上限截断且首行完整。
func TestBoundaryResourceGuardLogsTruncation(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	guard, _, _ := newGuard(stateRoot)
	dir, script := newAppDir(t, stateRoot, testAppName)
	if _, err := guard.Add(nodeop.AppSpec{Name: testAppName, Dir: dir, Script: script}); err != nil {
		t.Fatalf("准备 guard.add 失败: %v", err)
	}

	var content strings.Builder
	content.WriteString("FIRST-LINE-DO-NOT-KEEP\n")
	const lineCount = 4000
	for i := 0; i < lineCount; i++ {
		fmt.Fprintf(&content, "line-%04d-%s\n", i, strings.Repeat("x", 20))
	}
	content.WriteString("TAIL-MARKER-LAST\n")
	logPath := guard.LogPath(testAppName)
	writeFile(t, logPath, content.String(), nodeop.GuardLogFileMode)
	logSize := mustFileSize(t, logPath)
	if logSize <= nodeop.GuardMaxLogBytes {
		t.Fatalf("夹具日志 %d 字节未超过 %d，截断断言不成立", logSize, nodeop.GuardMaxLogBytes)
	}

	linePattern := regexp.MustCompile(`^line-[0-9]{4}-x+$`)
	check := func(t *testing.T, requested int, wantRequested, wantReturned int) nodeop.GuardLogsResult {
		t.Helper()
		params := formatJSON(t, map[string]any{"name": testAppName, "lines": requested})
		raw, perr := call(t, newFakeHost(), guard, stateRoot, "runtime-node.guard.logs", params)
		raw = requireNoError(t, "guard.logs", raw, perr)
		result := decodeResult[nodeop.GuardLogsResult](t, "guard.logs", raw)
		if result.Bytes != logSize {
			t.Fatalf("日志总字节=%d，期望 %d", result.Bytes, logSize)
		}
		if !result.Truncated {
			t.Fatalf("日志 %d 字节超过 %d，truncated 应为 true", logSize, nodeop.GuardMaxLogBytes)
		}
		if result.Requested != wantRequested {
			t.Fatalf("requested=%d，期望 %d", result.Requested, wantRequested)
		}
		if result.Returned != wantReturned {
			t.Fatalf("returned=%d，期望 %d", result.Returned, wantReturned)
		}
		if len(result.Lines) != wantReturned {
			t.Fatalf("lines 长度=%d，期望 %d", len(result.Lines), wantReturned)
		}
		joined := strings.Join(result.Lines, "\n")
		if len(joined) > nodeop.GuardMaxLogBytes {
			t.Fatalf("返回内容 %d 字节超过读取上限 %d", len(joined), nodeop.GuardMaxLogBytes)
		}
		if strings.Contains(joined, "FIRST-LINE-DO-NOT-KEEP") {
			t.Fatal("截断窗口之外的首行不应出现在尾部结果里")
		}
		if result.Lines[result.Returned-1] != "TAIL-MARKER-LAST" {
			t.Fatalf("末行=%q，期望 TAIL-MARKER-LAST", result.Lines[result.Returned-1])
		}
		for _, line := range result.Lines[:result.Returned-1] {
			if !linePattern.MatchString(line) {
				t.Fatalf("出现被截断的半行（应丢弃窗口内首个不完整行）: %q", line)
			}
		}
		return result
	}

	check(t, 50, 50, 50)
	// 超过上限的行数被夹到 500；0 表示默认 100 行。
	if got := check(t, 10000, nodeop.GuardMaxLogLines, nodeop.GuardMaxLogLines); got.Returned != nodeop.GuardMaxLogLines {
		t.Fatalf("最大行数夹取失败: %+v", got)
	}
	check(t, 0, nodeop.GuardDefaultLogLines, nodeop.GuardDefaultLogLines)
}

// TestBoundaryResourceExtOutputTruncated 断言 npm 输出首尾保留 + 中间截断 + truncated 标记。
func TestBoundaryResourceExtOutputTruncated(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	host := newFakeHost()
	huge := strings.Repeat("A", nodeop.MaxNpmOutputBytes*3)
	host.installResult = nodeop.ExtInstallResult{Output: huge}
	host.removeResult = nodeop.ExtRemoveResult{Output: huge}

	raw, perr := call(t, host, nil, stateRoot, "runtime-node.ext.install", `{"packages":["chalk"]}`)
	raw = requireNoError(t, "ext.install", raw, perr)
	installed := decodeResult[nodeop.ExtInstallResult](t, "ext.install", raw)
	if !installed.Truncated {
		t.Fatal("200 KiB 输出应标记 truncated=true")
	}
	if !strings.Contains(installed.Output, "[输出截断") {
		t.Fatalf("截断输出缺少标记: %q", installed.Output[:min(80, len(installed.Output))])
	}
	if len(installed.Output) > nodeop.MaxNpmOutputBytes+128 {
		t.Fatalf("截断后 %d 字节仍远超上限 %d", len(installed.Output), nodeop.MaxNpmOutputBytes)
	}
	if !strings.HasPrefix(installed.Output, "A") || !strings.HasSuffix(installed.Output, "A") {
		t.Fatal("截断应保留首尾两段（前缀/后缀丢失）")
	}

	raw, perr = call(t, host, nil, stateRoot, "runtime-node.ext.remove", `{"packages":["chalk"]}`)
	raw = requireNoError(t, "ext.remove", raw, perr)
	removed := decodeResult[nodeop.ExtRemoveResult](t, "ext.remove", raw)
	if !removed.Truncated || !strings.Contains(removed.Output, "[输出截断") {
		t.Fatalf("ext.remove 输出未截断: truncated=%v", removed.Truncated)
	}
}

// TestBoundaryResourceExtPackageLimit 断言单次包数上限与包名白名单（选项注入 / 路径穿越）。
func TestBoundaryResourceExtPackageLimit(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	host := newFakeHost()

	maxPackages := make([]string, 0, nodeop.MaxExtPackages)
	for i := 0; i < nodeop.MaxExtPackages; i++ {
		maxPackages = append(maxPackages, fmt.Sprintf("pkg%02d", i))
	}
	raw, perr := call(t, host, nil, stateRoot, "runtime-node.ext.install", formatJSON(t, map[string]any{"packages": maxPackages}))
	requireNoError(t, "上限内包数", raw, perr)
	if calls := host.installCalls(); len(calls) != 1 || len(calls[0].packages) != nodeop.MaxExtPackages {
		t.Fatalf("上限内包未完整传给执行面: %+v", calls)
	}

	over := append(append([]string(nil), maxPackages...), "pkg-over")
	raw, perr = call(t, host, nil, stateRoot, "runtime-node.ext.install", formatJSON(t, map[string]any{"packages": over}))
	requireError(t, "超过包数上限", raw, perr, "E_INVALID", "上限")
	if calls := host.installCalls(); len(calls) != 1 {
		t.Fatalf("超限请求不应触达执行面，调用数=%d", len(calls))
	}

	rejected := []string{"-g", "@scope/pkg", "chalk; rm -rf /", "chalk 5.0.0", "../escape", "chalk==5.0.0;evil", ""}
	for _, spec := range rejected {
		spec := spec
		raw, perr = call(t, host, nil, stateRoot, "runtime-node.ext.install", formatJSON(t, map[string]any{"packages": []string{spec}}))
		requireError(t, "非法包名 "+spec, raw, perr, "E_INVALID", "包名")
	}
	if calls := host.installCalls(); len(calls) != 1 {
		t.Fatalf("非法包名不应触达执行面，调用数=%d", len(calls))
	}

	// 反证：带 ==版本 的合法规格仍可安装。
	raw, perr = call(t, host, nil, stateRoot, "runtime-node.ext.install", `{"packages":["chalk==5.0.0"]}`)
	requireNoError(t, "带版本合法包名", raw, perr)
	if calls := host.installCalls(); len(calls) != 2 || calls[1].packages[0] != "chalk==5.0.0" {
		t.Fatalf("合法包名未传给执行面: %+v", calls)
	}
}

// TestBoundaryResourceProjectScanLimits 断言 package.json 大小、扫描深度与目录条目上限。
func TestBoundaryResourceProjectScanLimits(t *testing.T) {
	t.Parallel()
	exec := nodeop.NewExecutor()

	t.Run("package.json 超过 64 KiB 跳过并告警", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		payload := `{"name":"oversized"}` + strings.Repeat(" ", nodeop.MaxPackageJSONBytes)
		writeFile(t, filepath.Join(root, "package.json"), payload, 0o644)
		result, err := exec.Projects(root)
		if err != nil {
			t.Fatalf("Projects 失败: %v", err)
		}
		if result.Count != 0 {
			t.Fatalf("超大 package.json 不应计入项目: %+v", result.Projects)
		}
		if !warningsContain(result.Warnings, "超过") {
			t.Fatalf("缺少超限 warning: %v", result.Warnings)
		}
	})

	t.Run("恰好 64 KiB 仍可解析（边界包含）", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		base := `{"name":"exact","version":"1.0.0"}`
		payload := base + strings.Repeat(" ", nodeop.MaxPackageJSONBytes-len(base))
		if len(payload) != nodeop.MaxPackageJSONBytes {
			t.Fatalf("夹具长度=%d，期望 %d", len(payload), nodeop.MaxPackageJSONBytes)
		}
		writeFile(t, filepath.Join(root, "package.json"), payload, 0o644)
		result, err := exec.Projects(root)
		if err != nil {
			t.Fatalf("Projects 失败: %v", err)
		}
		if result.Count != 1 || result.Projects[0].Name != "exact" {
			t.Fatalf("恰好上限的文件应被解析: %+v", result)
		}
	})

	t.Run("坏 JSON 跳过并告警", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "package.json"), `{bad`, 0o644)
		result, err := exec.Projects(root)
		if err != nil {
			t.Fatalf("Projects 失败: %v", err)
		}
		if result.Count != 0 || !warningsContain(result.Warnings, "解析失败") {
			t.Fatalf("坏 JSON 处理不符合预期: count=%d warnings=%v", result.Count, result.Warnings)
		}
	})

	t.Run("扫描深度上限 3", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		shallow := filepath.Join(root, "a", "b", "c")
		deep := filepath.Join(root, "x", "b", "c", "d")
		for _, dir := range []string{shallow, deep} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("建目录失败: %v", err)
			}
			writeFile(t, filepath.Join(dir, "package.json"), `{"name":"`+filepath.Base(dir)+`"}`, 0o644)
		}
		result, err := exec.Projects(root)
		if err != nil {
			t.Fatalf("Projects 失败: %v", err)
		}
		if result.Count != 1 || result.Projects[0].Path != shallow {
			t.Fatalf("深度上限判定错误: %+v", result.Projects)
		}
	})

	t.Run("目录条目上限 200", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for i := 0; i < nodeop.MaxScanEntries+10; i++ {
			if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("d%03d", i)), 0o755); err != nil {
				t.Fatalf("建目录失败: %v", err)
			}
		}
		result, err := exec.Projects(root)
		if err != nil {
			t.Fatalf("Projects 失败: %v", err)
		}
		if !warningsContain(result.Warnings, "上限") {
			t.Fatalf("缺少条目上限 warning: %v", result.Warnings)
		}
	})

	t.Run("跳过 node_modules 与隐藏目录，读取锁文件与依赖数", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		app := filepath.Join(root, "app")
		if err := os.MkdirAll(app, 0o755); err != nil {
			t.Fatalf("建目录失败: %v", err)
		}
		writeFile(t, filepath.Join(app, "package.json"), `{"name":"demo","engines":{"node":">=18"},"dependencies":{"a":"1","b":"2"}}`, 0o644)
		writeFile(t, filepath.Join(app, "package-lock.json"), `{}`, 0o644)
		for _, dir := range []string{filepath.Join(root, "node_modules", "pkg"), filepath.Join(root, ".cache")} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("建目录失败: %v", err)
			}
			writeFile(t, filepath.Join(dir, "package.json"), `{"name":"hidden"}`, 0o644)
		}
		result, err := exec.Projects(root)
		if err != nil {
			t.Fatalf("Projects 失败: %v", err)
		}
		if result.Count != 1 {
			t.Fatalf("应只发现 app 一个项目: %+v", result.Projects)
		}
		project := result.Projects[0]
		if project.Name != "demo" || project.EnginesNode != ">=18" {
			t.Fatalf("项目元数据错误: %+v", project)
		}
		if project.DependenciesCount != 2 || !project.HasLock {
			t.Fatalf("依赖数/锁文件判定错误: %+v", project)
		}
	})
}

// TestBoundaryResourceGuardLimits 断言守护配置的三条硬上限（应用数 / 参数个数 / 参数长度）。
func TestBoundaryResourceGuardLimits(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	guard, _, _ := newGuard(stateRoot)
	dir, script := newAppDir(t, stateRoot, testAppName)

	for i := 0; i < nodeop.GuardMaxApps; i++ {
		spec := nodeop.AppSpec{Name: fmt.Sprintf("app-%02d", i), Dir: dir, Script: script}
		if _, err := guard.Add(spec); err != nil {
			t.Fatalf("添加第 %d 个应用失败: %v", i, err)
		}
	}
	if _, err := guard.Add(nodeop.AppSpec{Name: "app-over", Dir: dir, Script: script}); err == nil {
		t.Fatalf("超过 %d 个应用仍被接受", nodeop.GuardMaxApps)
	} else if !strings.Contains(err.Error(), "上限") {
		t.Fatalf("超限错误未说明上限: %v", err)
	}
	apps, ok := readAppsFile(t, stateRoot)
	if !ok || len(apps) != nodeop.GuardMaxApps {
		t.Fatalf("注册表应有 %d 条，实际 %d（ok=%v）", nodeop.GuardMaxApps, len(apps), ok)
	}

	// 参数上限用独立状态目录：上面已经占满 32 个应用名额，同一 Guard 不能再加。
	argsRoot := t.TempDir()
	argsGuard, _, _ := newGuard(argsRoot)
	argsDir, argsScript := newAppDir(t, argsRoot, "args")

	maxArgs := make([]string, nodeop.GuardMaxArgs)
	for i := range maxArgs {
		maxArgs[i] = fmt.Sprintf("--arg-%02d", i)
	}
	if _, err := argsGuard.Add(nodeop.AppSpec{Name: "args-ok", Dir: argsDir, Script: argsScript, Args: maxArgs}); err != nil {
		t.Fatalf("参数个数上限内应接受: %v", err)
	}
	overArgs := append(append([]string(nil), maxArgs...), "--one-more")
	if _, err := argsGuard.Add(nodeop.AppSpec{Name: "args-over", Dir: argsDir, Script: argsScript, Args: overArgs}); err == nil {
		t.Fatalf("超过 %d 个参数仍被接受", nodeop.GuardMaxArgs)
	} else if !strings.Contains(err.Error(), "最多") {
		t.Fatalf("参数个数超限错误未说明上限: %v", err)
	}

	lenRoot := t.TempDir()
	lenGuard, _, _ := newGuard(lenRoot)
	lenDir, lenScript := newAppDir(t, lenRoot, "arglen")

	maxLen := strings.Repeat("a", nodeop.GuardMaxArgLen)
	spec, err := lenGuard.Add(nodeop.AppSpec{Name: "arglen-ok", Dir: lenDir, Script: lenScript, Args: []string{maxLen}})
	if err != nil {
		t.Fatalf("参数长度上限内应接受: %v", err)
	}
	if len(spec.Args) != 1 || len(spec.Args[0]) != nodeop.GuardMaxArgLen {
		t.Fatalf("参数长度上限值被改动: %d", len(spec.Args[0]))
	}
	long := strings.Repeat("a", nodeop.GuardMaxArgLen+1)
	if _, err := lenGuard.Add(nodeop.AppSpec{Name: "arglen-over", Dir: lenDir, Script: lenScript, Args: []string{long}}); err == nil {
		t.Fatalf("超过 %d 字符的参数仍被接受", nodeop.GuardMaxArgLen)
	} else if !strings.Contains(err.Error(), "参数过长") {
		t.Fatalf("参数长度超限错误未说明上限: %v", err)
	}
}

// TestBoundaryResourceCommandTimeout 断言外部命令 5s 硬超时：假 node 先输出版本再睡 12 秒，
// 超过 CommandTimeout 后进程被杀、版本不被采信。若把超时改成"设了常量但没生效"，
// 本用例会等到 12 秒——用 elapsed 上界把假通过挡掉。
func TestBoundaryResourceCommandTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 下用 sh 脚本造慢 node 不具可移植性")
	}
	sleepBin := "/bin/sleep"
	if _, err := os.Stat(sleepBin); err != nil {
		t.Skipf("缺少 %s，无法构造慢命令: %v", sleepBin, err)
	}
	fakeBinDir := t.TempDir()
	fakeNode := filepath.Join(fakeBinDir, "node")
	writeFile(t, fakeNode, "#!/bin/sh\necho v99.0.0\nexec "+sleepBin+" 12\n", 0o755)
	t.Setenv("PATH", fakeBinDir)
	t.Setenv("HOME", t.TempDir()) // 排除 ~/.nvm 的真实安装干扰

	started := time.Now()
	result, err := nodeop.NewExecutor().Versions()
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("Versions 失败: %v", err)
	}
	if elapsed < nodeop.CommandTimeout-500*time.Millisecond {
		t.Fatalf("耗时 %s 短于命令超时 %s：假 node 的 --version 没有被等待/超时", elapsed, nodeop.CommandTimeout)
	}
	if elapsed >= 10*time.Second {
		t.Fatalf("耗时 %s 接近假 node 的 12s 睡眠：命令超时未生效", elapsed)
	}
	for _, item := range result.Versions {
		if item.Version == "99.0.0" {
			t.Fatalf("超时进程输出版本被采信: %+v", item)
		}
	}
	t.Logf("慢 node 在 %s 内被超时跳过（上限 %s），检测到 %d 个真实版本", elapsed, nodeop.CommandTimeout, result.Count)
}

// warningsContain 判断 warnings 中是否有任意一条包含片段。
func warningsContain(warnings []string, sub string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, sub) {
			return true
		}
	}
	return false
}

// min 取两整数较小值（Go 1.21 起内置 min，这里保留局部函数避免与旧工具链混淆）。
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

package boundary

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-node/internal/nodeop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 异常输入（判据① 第 1 类）。
//
// 三个层次，全部走真实分发入口 nodeop.Call：
//  1. 方法名：16 个已声明方法必须各自落到正确执行面；域不符 / 大小写不符 / 未声明动词 /
//     裸动词 / 首尾空白一律 E_NOTFOUND，且不触达任何执行面（不是"先执行再报错"）。
//  2. 参数形状：null / 数组 / 标量 / 空载荷 / 多对象 / 未知字段对**每个**方法都必须是 E_INVALID，
//     且不触达执行面、不落盘。
//  3. 必填参数缺失：root / 名称 / 入口脚本 / 包列表缺失时给明确指出字段的文案，不 panic、
//     不写半个状态文件。
//
// 与 internal/nodeop/call_test.go 的分工：那里是单方法单点的白盒回归；这里按判据① 做
// **全方法矩阵**，并额外断言"错误路径没有副作用"（执行面零调用 + 状态目录为空）。

// allMethods 是 info.json method_capabilities 里的 16 个方法（方法面唯一清单）。
var allMethods = []string{
	"runtime-node.versions",
	"runtime-node.info",
	"runtime-node.projects",
	"runtime-node.doctor",
	"runtime-node.paths",
	"runtime-node.use",
	"runtime-node.guard.add",
	"runtime-node.guard.list",
	"runtime-node.guard.start",
	"runtime-node.guard.stop",
	"runtime-node.guard.restart",
	"runtime-node.guard.remove",
	"runtime-node.guard.logs",
	"runtime-node.ext.install",
	"runtime-node.ext.list",
	"runtime-node.ext.remove",
}

// dispatchFixture 是一次方法分发用例的假宿主上下文（每个子测试独享，互不串扰）。
type dispatchFixture struct {
	root     string
	host     *fakeHost
	guard    *nodeop.Guard
	io       *fakeGuardIO
	resolver *fakeResolver
	dir      string
	script   string
}

func newDispatchFixture(t *testing.T) *dispatchFixture {
	t.Helper()
	root := t.TempDir()
	guard, io, resolver := newGuard(root)
	dir, script := newAppDir(t, root, testAppName)
	return &dispatchFixture{
		root: root, host: guiHostWithVersions(), guard: guard, io: io, resolver: resolver,
		dir: dir, script: script,
	}
}

// addApp 通过真实分发注册应用（后续 guard.* 用例的前置状态）。
func (f *dispatchFixture) addApp(t *testing.T) {
	t.Helper()
	params := formatJSON(t, map[string]any{
		"name": testAppName, "dir": f.dir, "script": f.script, "args": []string{"--port", "18080"},
	})
	raw, perr := call(t, f.host, f.guard, f.root, "runtime-node.guard.add", params)
	requireNoError(t, "准备 guard.add", raw, perr)
}

// startApp 通过真实分发启动应用（stop / restart 用例的前置状态）。
func (f *dispatchFixture) startApp(t *testing.T) {
	t.Helper()
	params := formatJSON(t, map[string]any{"names": []string{testAppName}})
	raw, perr := call(t, f.host, f.guard, f.root, "runtime-node.guard.start", params)
	requireNoError(t, "准备 guard.start", raw, perr)
}

// TestBoundaryMethodDispatch 断言 16 个方法名都能落到正确执行面（真实外溢到假宿主）。
func TestBoundaryMethodDispatch(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		method  string
		prepare func(t *testing.T, f *dispatchFixture)
		params  func(t *testing.T, f *dispatchFixture) string
		check   func(t *testing.T, f *dispatchFixture, raw json.RawMessage)
	}{
		{
			name: "versions", method: "runtime-node.versions",
			params: func(*testing.T, *dispatchFixture) string { return `{}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.VersionsResult](t, "versions", raw)
				if result.Count != 1 || len(result.Versions) != 1 || result.Versions[0].Version != testVersion {
					t.Fatalf("versions 结果未透传假宿主: %+v", result)
				}
				if got := f.host.count("Versions"); got != 1 {
					t.Fatalf("Versions 执行面调用次数=%d，期望 1", got)
				}
			},
		},
		{
			name: "info", method: "runtime-node.info",
			params: func(*testing.T, *dispatchFixture) string { return `{"version":"v20.11.1"}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				decodeResult[nodeop.InfoResult](t, "info", raw)
				if got := f.host.count("Info"); got != 1 {
					t.Fatalf("Info 执行面调用次数=%d，期望 1", got)
				}
				if arg := f.host.arg("Info"); arg != testVersion {
					t.Fatalf("Info 收到版本=%q，期望归一化后的 %q", arg, testVersion)
				}
			},
		},
		{
			name: "projects", method: "runtime-node.projects",
			params: func(t *testing.T, f *dispatchFixture) string { return fmtRootParams(t, f.dir) },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				decodeResult[nodeop.ProjectsResult](t, "projects", raw)
				real, err := filepath.EvalSymlinks(f.dir)
				if err != nil {
					t.Fatalf("解析应用目录真实路径失败: %v", err)
				}
				if arg := f.host.arg("Projects"); arg != real {
					t.Fatalf("Projects 收到 root=%q，期望白名单解析后的 %q", arg, real)
				}
			},
		},
		{
			name: "doctor", method: "runtime-node.doctor",
			params: func(*testing.T, *dispatchFixture) string { return `{}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				decodeResult[nodeop.DoctorResult](t, "doctor", raw)
				if got := f.host.count("Doctor"); got != 1 {
					t.Fatalf("Doctor 执行面调用次数=%d，期望 1", got)
				}
				if arg := f.host.arg("Doctor"); arg != "" {
					t.Fatalf("doctor 未给 root 时应传空串，实际=%q", arg)
				}
			},
		},
		{
			name: "paths", method: "runtime-node.paths",
			params: func(*testing.T, *dispatchFixture) string { return `{}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				decodeResult[nodeop.PathsResult](t, "paths", raw)
				if got := f.host.count("Paths"); got != 1 {
					t.Fatalf("Paths 执行面调用次数=%d，期望 1", got)
				}
			},
		},
		{
			name: "use", method: "runtime-node.use",
			params: func(*testing.T, *dispatchFixture) string { return `{"version":"` + testVersion + `"}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.UseResult](t, "use", raw)
				if result.Version != testVersion || result.Cleared {
					t.Fatalf("use 结果=%+v，期望钉住 %s", result, testVersion)
				}
				if version, ok := readPinFile(t, f.root); !ok || version != testVersion {
					t.Fatalf("use 未落盘钉住记录: version=%q ok=%v", version, ok)
				}
			},
		},
		{
			name: "guard.add", method: "runtime-node.guard.add",
			params: func(t *testing.T, f *dispatchFixture) string {
				return formatJSON(t, map[string]any{"name": testAppName, "dir": f.dir, "script": f.script})
			},
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				spec := decodeResult[nodeop.AppSpec](t, "guard.add", raw)
				if spec.Name != testAppName || spec.Script != filepath.Join(f.dir, f.script) {
					t.Fatalf("guard.add 结果=%+v", spec)
				}
				apps, ok := readAppsFile(t, f.root)
				if !ok || len(apps) != 1 || apps[0].Name != testAppName {
					t.Fatalf("guard.add 未落盘注册表: apps=%+v", apps)
				}
			},
		},
		{
			name: "guard.list", method: "runtime-node.guard.list",
			prepare: func(t *testing.T, f *dispatchFixture) { f.addApp(t) },
			params:  func(*testing.T, *dispatchFixture) string { return `{}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.GuardListResult](t, "guard.list", raw)
				if result.Count != 1 || len(result.Apps) != 1 || result.Apps[0].Name != testAppName {
					t.Fatalf("guard.list 结果=%+v", result)
				}
				if want := filepath.Join(f.root, nodeop.GuardStateDir); result.Root != want {
					t.Fatalf("guard.list root=%q，期望 %q", result.Root, want)
				}
			},
		},
		{
			name: "guard.start", method: "runtime-node.guard.start",
			prepare: func(t *testing.T, f *dispatchFixture) { f.addApp(t) },
			params:  func(*testing.T, *dispatchFixture) string { return `{"names":["` + testAppName + `"]}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.GuardActionResult](t, "guard.start", raw)
				if result.Action != "start" || result.Started != 1 || result.Failed != 0 {
					t.Fatalf("guard.start 结果=%+v", result)
				}
				if got := f.io.spawnCount(); got != 1 {
					t.Fatalf("Spawn 调用次数=%d，期望 1", got)
				}
			},
		},
		{
			name: "guard.stop", method: "runtime-node.guard.stop",
			prepare: func(t *testing.T, f *dispatchFixture) {
				f.addApp(t)
				f.startApp(t)
			},
			params: func(*testing.T, *dispatchFixture) string { return `{"names":["` + testAppName + `"]}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.GuardActionResult](t, "guard.stop", raw)
				if result.Action != "stop" || result.Stopped != 1 || result.Failed != 0 {
					t.Fatalf("guard.stop 结果=%+v", result)
				}
				if got := f.io.signalCount(); got == 0 {
					t.Fatal("guard.stop 未向进程发信号")
				}
			},
		},
		{
			name: "guard.restart", method: "runtime-node.guard.restart",
			prepare: func(t *testing.T, f *dispatchFixture) {
				f.addApp(t)
				f.startApp(t)
			},
			params: func(*testing.T, *dispatchFixture) string { return `{"name":"` + testAppName + `"}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.GuardActionResult](t, "guard.restart", raw)
				if result.Action != "restart" || result.Count != 1 || result.Started != 1 {
					t.Fatalf("guard.restart 结果=%+v", result)
				}
				if got := f.io.spawnCount(); got != 2 {
					t.Fatalf("start + restart 应 Spawn 2 次，实际 %d", got)
				}
			},
		},
		{
			name: "guard.remove", method: "runtime-node.guard.remove",
			prepare: func(t *testing.T, f *dispatchFixture) { f.addApp(t) },
			params:  func(*testing.T, *dispatchFixture) string { return `{"name":"` + testAppName + `"}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[map[string]string](t, "guard.remove", raw)
				if result["status"] != "removed" {
					t.Fatalf("guard.remove 结果=%+v", result)
				}
				if apps, ok := readAppsFile(t, f.root); ok && len(apps) != 0 {
					t.Fatalf("guard.remove 后注册表仍有条目: %+v", apps)
				}
			},
		},
		{
			name: "guard.logs", method: "runtime-node.guard.logs",
			prepare: func(t *testing.T, f *dispatchFixture) { f.addApp(t) },
			params:  func(*testing.T, *dispatchFixture) string { return `{"name":"` + testAppName + `"}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.GuardLogsResult](t, "guard.logs", raw)
				if want := f.guard.LogPath(testAppName); result.Path != want {
					t.Fatalf("guard.logs path=%q，期望 %q", result.Path, want)
				}
				if result.Hint == "" {
					t.Fatal("尚未启动的应用读取日志时应给出空状态提示")
				}
			},
		},
		{
			name: "ext.install", method: "runtime-node.ext.install",
			params: func(*testing.T, *dispatchFixture) string { return `{"packages":["chalk"]}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.ExtInstallResult](t, "ext.install", raw)
				if len(result.Packages) != 1 || result.Packages[0] != "chalk" {
					t.Fatalf("ext.install packages=%v", result.Packages)
				}
				wantPrefix := filepath.Join(f.root, nodeop.DefaultGlobalSubdir)
				if result.Prefix != wantPrefix {
					t.Fatalf("ext.install prefix=%q，期望 %q", result.Prefix, wantPrefix)
				}
				calls := f.host.installCalls()
				if len(calls) != 1 || calls[0].prefix != wantPrefix || len(calls[0].packages) != 1 {
					t.Fatalf("扩展管理面收到调用=%+v", calls)
				}
			},
		},
		{
			name: "ext.list", method: "runtime-node.ext.list",
			params: func(*testing.T, *dispatchFixture) string { return `{}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.ExtListResult](t, "ext.list", raw)
				wantPrefix := filepath.Join(f.root, nodeop.DefaultGlobalSubdir)
				if result.Prefix != wantPrefix || result.Count != 0 {
					t.Fatalf("ext.list 结果=%+v", result)
				}
				if len(f.host.lists) != 1 || f.host.lists[0] != wantPrefix {
					t.Fatalf("扩展列表面收到前缀=%v", f.host.lists)
				}
			},
		},
		{
			name: "ext.remove", method: "runtime-node.ext.remove",
			params: func(*testing.T, *dispatchFixture) string { return `{"packages":["chalk"]}` },
			check: func(t *testing.T, f *dispatchFixture, raw json.RawMessage) {
				result := decodeResult[nodeop.ExtRemoveResult](t, "ext.remove", raw)
				if len(result.Removed) != 1 || result.Removed[0] != "chalk" {
					t.Fatalf("ext.remove removed=%v", result.Removed)
				}
				if calls := f.host.removeCalls(); len(calls) != 1 || len(calls[0].packages) != 1 {
					t.Fatalf("扩展移除面收到调用=%+v", calls)
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := newDispatchFixture(t)
			if tc.prepare != nil {
				tc.prepare(t, fixture)
			}
			params := tc.params(t, fixture)
			raw, perr := call(t, fixture.host, fixture.guard, fixture.root, tc.method, params)
			raw = requireNoError(t, tc.method, raw, perr)
			tc.check(t, fixture, raw)
		})
	}
}

// TestBoundaryMethodNamesRejected 断言非声明方法名一律 E_NOTFOUND，且不触达执行面。
func TestBoundaryMethodNamesRejected(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host := guiHostWithVersions()
	guard, _, _ := newGuard(root)

	names := []string{
		"",
		"versions",
		"runtime-node",
		"runtime-node.",
		"runtime-node..versions",
		"Runtime-Node.versions",
		"runtime-node.Versions",
		"runtime-node.versions ",
		" runtime-node.versions",
		"site.create",
		"runtime-node.exec",
		"runtime-node.allocatePort",
		"runtime-node.guard.exec",
		"runtime-node.ext",
		"runtime-node.guard.addx",
	}
	for _, method := range names {
		method := method
		t.Run(method, func(t *testing.T) {
			raw, perr := call(t, host, guard, root, method, `{}`)
			requireError(t, "method="+method, raw, perr, pluginapi.E_NOTFOUND, "未知方法")
		})
	}
	for _, sink := range []string{"Versions", "Info", "Projects", "Doctor", "Paths", "InstallPackages", "ListPackages", "RemovePackages"} {
		if got := host.count(sink); got != 0 {
			t.Fatalf("未知方法不应触达执行面 %s，实际调用 %d 次", sink, got)
		}
	}
	if len(host.installCalls())+len(host.removeCalls()) != 0 {
		t.Fatal("未知方法触达了扩展管理面")
	}
	dirIsEmpty(t, root)
}

// TestBoundaryParamShapesRejected 断言畸形参数形状对 16 个方法都回 E_INVALID 且无副作用。
func TestBoundaryParamShapesRejected(t *testing.T) {
	t.Parallel()
	shapes := []string{
		``,               // 空载荷（连接层缺 params）
		`null`,           // null
		`[]`,             // 数组
		`"root"`,         // 字符串
		`123`,            // 数字
		`true`,           // 布尔
		`{} {}`,          // 多对象
		`{"root":}`,      // 非法 JSON
		"{\"__junk\":1}", // 未知字段（所有方法都声明了显式字段并 DisallowUnknownFields）
	}
	for _, method := range allMethods {
		method := method
		for _, shape := range shapes {
			shape := shape
			t.Run(method+"/"+shape, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				host := newFakeHost()
				guard, _, _ := newGuard(root)
				raw, perr := call(t, host, guard, root, method, shape)
				requireError(t, method+" "+shape, raw, perr, pluginapi.E_INVALID)
				for _, sink := range []string{"Versions", "Info", "Projects", "Doctor", "Paths"} {
					if got := host.count(sink); got != 0 {
						t.Fatalf("%s 参数非法时触达了执行面 %s（%d 次）", method, sink, got)
					}
				}
				if len(host.installCalls())+len(host.removeCalls()) != 0 {
					t.Fatalf("%s 参数非法时触达了扩展管理面", method)
				}
				dirIsEmpty(t, root)
			})
		}
	}
}

// TestBoundaryMissingRequiredParams 断言必填参数缺失时给出字段级、可操作文案且不落盘。
func TestBoundaryMissingRequiredParams(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		method  string
		prepare func(t *testing.T, root string) string
		params  func(t *testing.T, root string) string
		wantMsg []string
	}{
		{
			name: "projects 缺 root", method: "runtime-node.projects",
			params:  func(*testing.T, string) string { return `{}` },
			wantMsg: []string{"root"},
		},
		{
			name: "projects root 为空", method: "runtime-node.projects",
			params:  func(*testing.T, string) string { return `{"root":""}` },
			wantMsg: []string{"root"},
		},
		{
			name: "projects root 类型错误", method: "runtime-node.projects",
			params:  func(*testing.T, string) string { return `{"root":123}` },
			wantMsg: []string{"参数"},
		},
		{
			name: "guard.add 缺应用名", method: "runtime-node.guard.add",
			params:  func(*testing.T, string) string { return `{}` },
			wantMsg: []string{"应用名"},
		},
		{
			name: "guard.add 缺目录", method: "runtime-node.guard.add",
			params:  func(*testing.T, string) string { return `{"name":"app-a","script":"app.js"}` },
			wantMsg: []string{"目录"},
		},
		{
			name: "guard.add 缺入口脚本", method: "runtime-node.guard.add",
			prepare: func(t *testing.T, root string) string {
				dir, _ := newAppDir(t, root, testAppName)
				return dir
			},
			params: func(_ *testing.T, root string) string {
				return formatJSON(t, map[string]string{"name": testAppName, "dir": filepath.Join(root, "apps", testAppName)})
			},
			wantMsg: []string{"入口脚本"},
		},
		{
			name: "guard.restart 缺名称", method: "runtime-node.guard.restart",
			params:  func(*testing.T, string) string { return `{}` },
			wantMsg: []string{"应用名"},
		},
		{
			name: "guard.remove 缺名称", method: "runtime-node.guard.remove",
			params:  func(*testing.T, string) string { return `{}` },
			wantMsg: []string{"应用名"},
		},
		{
			name: "guard.logs 缺名称", method: "runtime-node.guard.logs",
			params:  func(*testing.T, string) string { return `{}` },
			wantMsg: []string{"应用名"},
		},
		{
			name: "ext.install 缺包名", method: "runtime-node.ext.install",
			params:  func(*testing.T, string) string { return `{"packages":[]}` },
			wantMsg: []string{"包名"},
		},
		{
			name: "ext.remove 缺包名", method: "runtime-node.ext.remove",
			params:  func(*testing.T, string) string { return `{"packages":[]}` },
			wantMsg: []string{"包名"},
		},
		{
			name: "info 版本格式非法", method: "runtime-node.info",
			params:  func(*testing.T, string) string { return `{"version":"1.2"}` },
			wantMsg: []string{"version"},
		},
		{
			name: "use 版本未安装", method: "runtime-node.use",
			params:  func(*testing.T, string) string { return `{"version":"99.9.9"}` },
			wantMsg: []string{"未安装"},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			host := guiHostWithVersions()
			guard, _, _ := newGuard(root)
			if tc.prepare != nil {
				tc.prepare(t, root)
			}
			raw, perr := call(t, host, guard, root, tc.method, tc.params(t, root))
			requireError(t, tc.name, raw, perr, pluginapi.E_INVALID, tc.wantMsg...)
			// 参数错误绝不允许写状态：use 不得留下钉住记录，guard.* 不得建注册表。
			if version, ok := readPinFile(t, root); ok {
				t.Fatalf("%s 失败却写了钉住记录: %s", tc.name, version)
			}
			if apps, ok := readAppsFile(t, root); ok && len(apps) != 0 {
				t.Fatalf("%s 失败却写了守护注册表: %+v", tc.name, apps)
			}
		})
	}
}

// TestBoundaryUnknownFieldRejected 单独钉住 strictUnmarshal 的 DisallowUnknownFields 契约：
// 多给一个字段就是 E_INVALID，绝不能静默忽略（防「界面上写错了但保存成功」）。
func TestBoundaryUnknownFieldRejected(t *testing.T) {
	t.Parallel()
	for _, method := range allMethods {
		method := method
		t.Run(method, func(t *testing.T) {
			root := t.TempDir()
			host := newFakeHost()
			guard, _, _ := newGuard(root)
			raw, perr := call(t, host, guard, root, method, `{"__unknown_field":true}`)
			requireError(t, method, raw, perr, pluginapi.E_INVALID)
		})
	}
	// 反证：合法形状不能被同一条"永远报错"的路径误伤。
	root := t.TempDir()
	host := newFakeHost()
	guard, _, _ := newGuard(root)
	raw, perr := call(t, host, guard, root, "runtime-node.versions", `{}`)
	requireNoError(t, "合法空对象反证", raw, perr)
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("状态目录应仍可访问: %v", err)
	}
}

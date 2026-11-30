// Package boundary 覆盖 PLUGIN-CATALOG 判据① 要求的四类边界用例：
// 异常输入 / 并发 / 权限不足 / 资源耗尽，并随 `make check`（go test ./...）与
// `make race`（go test -race ./tests/boundary/...）进 CI。
//
// 测试口径：runtime-node 是单 module 仓库，tests/boundary 可以 import internal/nodeop，
// 因此边界用例直接走**真实分发入口** nodeop.Call —— 二进制 serve 循环调用的就是它。
// 宿主侧（Executor / ExtManager / GuardIO / 运行时解析 / 状态目录）全部换成 helper 里的
// 假实现：不读真实 PATH、不拉真实子进程、不写宿主目录，用例既真实又确定，可安全并发。
//
// 与 tests/fault 的分工：
//   - tests/fault   : 四类运行时故障注入（kill / timeout / disk / cgroup）
//   - tests/boundary: 判据① 的四个边界维度，并发用例在 -race 插桩下由 make race 守门
//
// 本文件只放假宿主、断言与夹具；四类断言分别在
// invalid_input_test.go / permission_test.go / resource_test.go / concurrency_test.go。
package boundary

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-node/internal/nodeop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 测试用的固定取值：版本号与名称都来自真实契约（guard 名称正则 / semver 形状）。
const (
	testAppName = "app-a"
	testVersion = "20.11.1"
)

// openExecutor 是并发安全的假执行面：返回预置结果并记录每个方法被调用的次数与入参。
// 次数用于证明「参数校验失败时根本没有走到执行面」，入参用于证明 root 经白名单解析后传递。
type openExecutor struct {
	mu     sync.Mutex
	calls  map[string]int
	args   map[string]string
	errors map[string]error

	versions nodeop.VersionsResult
	info     nodeop.InfoResult
	projects nodeop.ProjectsResult
	doctor   nodeop.DoctorResult
	paths    nodeop.PathsResult
}

func newOpenExecutor() *openExecutor {
	return &openExecutor{
		calls:  map[string]int{},
		args:   map[string]string{},
		errors: map[string]error{},
	}
}

func (e *openExecutor) record(method string) {
	e.calls[method]++
}

func (e *openExecutor) count(method string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[method]
}

func (e *openExecutor) arg(method string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.args[method]
}

func (e *openExecutor) Versions() (nodeop.VersionsResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.record("Versions")
	return e.versions, e.errors["Versions"]
}

func (e *openExecutor) Info(version string) (nodeop.InfoResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.record("Info")
	e.args["Info"] = version
	return e.info, e.errors["Info"]
}

func (e *openExecutor) Projects(root string) (nodeop.ProjectsResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.record("Projects")
	e.args["Projects"] = root
	return e.projects, e.errors["Projects"]
}

func (e *openExecutor) Doctor(root string) (nodeop.DoctorResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.record("Doctor")
	e.args["Doctor"] = root
	return e.doctor, e.errors["Doctor"]
}

func (e *openExecutor) Paths() (nodeop.PathsResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.record("Paths")
	return e.paths, e.errors["Paths"]
}

// extCall 记录一次扩展管理调用（前缀 + 包列表）。
type extCall struct {
	prefix   string
	packages []string
}

// extRecorder 是假扩展管理面：记录调用并返回预置结果。
type extRecorder struct {
	mu       sync.Mutex
	installs []extCall
	removes  []extCall
	lists    []string

	installResult nodeop.ExtInstallResult
	listResult    nodeop.ExtListResult
	removeResult  nodeop.ExtRemoveResult
	err           error
}

func (r *extRecorder) InstallPackages(prefix string, packages []string) (nodeop.ExtInstallResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.installs = append(r.installs, extCall{prefix: prefix, packages: append([]string(nil), packages...)})
	return r.installResult, r.err
}

func (r *extRecorder) ListPackages(prefix string) (nodeop.ExtListResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lists = append(r.lists, prefix)
	return r.listResult, r.err
}

func (r *extRecorder) RemovePackages(prefix string, packages []string) (nodeop.ExtRemoveResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removes = append(r.removes, extCall{prefix: prefix, packages: append([]string(nil), packages...)})
	return r.removeResult, r.err
}

func (r *extRecorder) installCalls() []extCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]extCall(nil), r.installs...)
}

func (r *extRecorder) removeCalls() []extCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]extCall(nil), r.removes...)
}

// fakeHost 同时实现 nodeop.Executor 与 nodeop.ExtManager，是 Call 的假宿主。
type fakeHost struct {
	*openExecutor
	*extRecorder
}

func newFakeHost() *fakeHost {
	return &fakeHost{openExecutor: newOpenExecutor(), extRecorder: &extRecorder{}}
}

// fakeGuardIO 是假进程操作面：Spawn 记录并给 PID，Signal 直接标记死亡，
// Probe 据此返回存活状态。用例不依赖真实 /proc，也不会真的拉起进程。
type fakeGuardIO struct {
	mu      sync.Mutex
	nextPID int
	alive   map[int]bool
	spawns  []nodeop.SpawnSpec
	signals []signalRecord
}

type signalRecord struct {
	pid   int
	force bool
}

func newFakeGuardIO() *fakeGuardIO {
	return &fakeGuardIO{nextPID: 4000, alive: map[int]bool{}}
}

func (f *fakeGuardIO) Spawn(spec nodeop.SpawnSpec) (nodeop.SpawnResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextPID++
	f.alive[f.nextPID] = true
	f.spawns = append(f.spawns, spec)
	return nodeop.SpawnResult{PID: f.nextPID, StartTicks: uint64(f.nextPID)}, nil
}

func (f *fakeGuardIO) Signal(pid int, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signals = append(f.signals, signalRecord{pid: pid, force: force})
	delete(f.alive, pid)
	return nil
}

func (f *fakeGuardIO) Probe(pid int) (nodeop.ProcInfo, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.alive[pid] {
		return nodeop.ProcInfo{}, false
	}
	return nodeop.ProcInfo{StartTicks: uint64(pid), RSSKB: 1024}, true
}

func (f *fakeGuardIO) spawnCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.spawns)
}

func (f *fakeGuardIO) signalCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.signals)
}

// fakeResolver 把任意版本解析为固定可执行文件，并记录被请求的版本。
type fakeResolver struct {
	mu      sync.Mutex
	bin     string
	err     error
	version []string
}

func (r *fakeResolver) ResolveBin(version string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.version = append(r.version, version)
	if r.err != nil {
		return "", r.err
	}
	if r.bin == "" {
		return "/bin/true", nil
	}
	return r.bin, nil
}

// newGuard 构造带假进程操作面与假版本解析的守护实例。
func newGuard(stateRoot string) (*nodeop.Guard, *fakeGuardIO, *fakeResolver) {
	io := newFakeGuardIO()
	resolver := &fakeResolver{}
	return nodeop.NewGuard(stateRoot, io, resolver), io, resolver
}

// call 走真实分发入口，并统一注入假守护（只有 guard.* 会用到它）。
func call(t *testing.T, host *fakeHost, guard *nodeop.Guard, stateRoot, method, params string) (json.RawMessage, *pluginapi.Error) {
	t.Helper()
	options := []nodeop.Option{}
	if guard != nil {
		options = append(options, nodeop.WithGuard(guard))
	}
	return nodeop.Call(method, json.RawMessage(params), stateRoot, host, options...)
}

// requireNoError 断言调用成功并返回结果载荷。
func requireNoError(t *testing.T, label string, result json.RawMessage, perr *pluginapi.Error) json.RawMessage {
	t.Helper()
	if perr != nil {
		t.Fatalf("%s 意外失败: code=%s message=%s", label, perr.Code, perr.Message)
	}
	if len(result) == 0 {
		t.Fatalf("%s 成功但结果为空", label)
	}
	return result
}

// requireError 断言错误码 + 文案片段，并断言错误响应不携带 result（协议 §9）。
func requireError(t *testing.T, label string, result json.RawMessage, perr *pluginapi.Error, code string, substrings ...string) *pluginapi.Error {
	t.Helper()
	if perr == nil {
		t.Fatalf("%s 期望 %s，实际成功: result=%s", label, code, result)
	}
	if perr.Code != code {
		t.Fatalf("%s 错误码=%q，期望 %q（message=%s）", label, perr.Code, code, perr.Message)
	}
	if len(perr.Message) == 0 {
		t.Fatalf("%s 错误文案为空", label)
	}
	for _, want := range substrings {
		if !strings.Contains(perr.Message, want) {
			t.Fatalf("%s 错误文案 %q 未包含 %q", label, perr.Message, want)
		}
	}
	if len(result) != 0 {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(result, &probe); err == nil && len(probe) > 0 {
			t.Fatalf("%s 错误响应不应携带 result，实际: %s", label, result)
		}
	}
	return perr
}

// decodeResult 把结果载荷解码为具体类型。
func decodeResult[T any](t *testing.T, label string, raw json.RawMessage) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s 结果解析失败: %v（result=%s）", label, err, raw)
	}
	return out
}

// newAppDir 在状态目录下建一个合法的应用目录与入口脚本（白名单内）。
func newAppDir(t *testing.T, stateRoot, sub string) (dir, script string) {
	t.Helper()
	dir = filepath.Join(stateRoot, "apps", sub)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建应用目录失败: %v", err)
	}
	script = filepath.Join(dir, "app.js")
	writeFile(t, script, "console.log('boundary');\n", 0o644)
	return dir, "app.js"
}

// writeFile 写一个测试夹具文件并断言成功。
func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("写文件 %s 失败: %v", path, err)
	}
}

// mustFileSize 返回文件字节数。
func mustFileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s 失败: %v", path, err)
	}
	return info.Size()
}

// readAppsFile 读取守护注册表（不存在时返回空表）。
func readAppsFile(t *testing.T, stateRoot string) ([]struct {
	Name   string `json:"name"`
	Dir    string `json:"dir"`
	Script string `json:"script"`
}, bool) {
	t.Helper()
	path := filepath.Join(stateRoot, nodeop.GuardStateDir, nodeop.GuardAppsFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false
		}
		t.Fatalf("读守护注册表失败: %v", err)
	}
	var file struct {
		Apps []struct {
			Name   string `json:"name"`
			Dir    string `json:"dir"`
			Script string `json:"script"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("守护注册表不是合法 JSON（原子写被破坏）: %v（内容=%s）", err, raw)
	}
	return file.Apps, true
}

// readPinFile 读取默认版本钉住记录（不存在时返回 false）。
func readPinFile(t *testing.T, stateRoot string) (string, bool) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateRoot, nodeop.PinFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		t.Fatalf("读钉住记录失败: %v", err)
	}
	var pin struct {
		Version string `json:"version"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(raw, &pin); err != nil {
		t.Fatalf("钉住记录不是合法 JSON: %v（内容=%s）", err, raw)
	}
	return pin.Version, true
}

// assertNoTempResidue 断言目录里没有原子写的 .tmp 残留。
func assertNoTempResidue(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("读目录 %s 失败: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("目录残留原子写临时文件: %s", filepath.Join(dir, entry.Name()))
		}
	}
}

// assertNoWorldAccess 断言文件/目录不向 other 开放任何权限位（防止状态泄漏）。
func assertNoWorldAccess(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s 失败: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm&0o007 != 0 {
		t.Fatalf("%s 权限 %04o 向 other 开放，期望不放行 other", path, perm)
	}
}

// dirIsEmpty 断言目录为空（用于证明异常入参没有落盘）。
func dirIsEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录 %s 失败: %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("异常入参不应落盘，目录 %s 出现了 %v", dir, names)
	}
}

// guiHostWithVersions 返回带一个已安装版本的假宿主。
func guiHostWithVersions() *fakeHost {
	host := newFakeHost()
	host.versions = nodeop.VersionsResult{
		Versions:       []nodeop.NodeVersion{{Version: testVersion, Path: "/fake/node", Source: nodeop.SourcePath, IsDefault: true}},
		DefaultVersion: testVersion,
	}
	return host
}

// formatJSON 把参数编码成 JSON 字符串（测试里拼夹具用）。
func formatJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("编码夹具参数失败: %v", err)
	}
	return string(raw)
}

// fmtRootParams 生成 {"root":...} 参数。
func fmtRootParams(t *testing.T, root string) string {
	t.Helper()
	return formatJSON(t, map[string]string{"root": root})
}

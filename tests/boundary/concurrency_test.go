package boundary

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-node/internal/nodeop"
)

// 并发（判据① 第 2 类）。
//
// 全部用例用 go func + sync.WaitGroup 真并发；`make race` 会以 -race 运行本目录，
// 因此这里断言的"无数据竞争"由 race detector 背书，不是口号。
//
// 覆盖面：
//  1. 共享 Guard 的注册表读 / 写：并发 Add（走真实 guard.add）+ 并发 List，终态必须恰好
//     N 条、无重复、按名称排序，且没有 .tmp 残留；
//  2. 原子可见性：一个写者反复替换同一应用声明，多个读者直接读 apps.json —— 任何时刻
//     读到的都必须是某次已提交的完整 JSON，绝不出现半截文件；
//  3. 默认版本钉住：一个写者交替钉两个版本，读者读 default-version.json，内容只能是
//     两个合法版本之一（原子写不撕裂）；终态等于最后一次写入；
//  4. 只读方法并发：共享假执行面上并发 versions 调用，全部成功且结果一致。
//
// 注意：goroutine 里不用 t.Fatalf / decodeResult（FailNow 只能由测试主 goroutine 调用）；
// 子 goroutine 的错误统一进 errorCollector，回到主 goroutine 再断言。

// errorCollector 汇总并发 goroutine 的错误。
type errorCollector struct {
	mu   sync.Mutex
	errs []string
}

func (c *errorCollector) addf(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.errs) < 10 {
		c.errs = append(c.errs, fmt.Sprintf(format, args...))
	}
}

func (c *errorCollector) summary() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.errs, "\n")
}

// TestBoundaryConcurrencyGuardRegistry 断言共享 Guard 下并发注册与列出的终态一致。
func TestBoundaryConcurrencyGuardRegistry(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	guard, io, _ := newGuard(stateRoot)
	host := newFakeHost()
	dir, script := newAppDir(t, stateRoot, testAppName)

	const (
		writers        = 16
		addsPerWriter  = 2
		expectApps     = writers * addsPerWriter
		concurrentRead = 4
	)
	if expectApps > nodeop.GuardMaxApps {
		t.Fatalf("夹具应用数 %d 超过 guard 上限 %d", expectApps, nodeop.GuardMaxApps)
	}
	// 参数在主 goroutine 里预编码，goroutine 内不再调用会 Fatal 的 helper。
	names := make([]string, 0, expectApps)
	paramsByName := make(map[string]string, expectApps)
	for w := 0; w < writers; w++ {
		for k := 0; k < addsPerWriter; k++ {
			name := fmt.Sprintf("app-%02d", w*addsPerWriter+k)
			names = append(names, name)
			paramsByName[name] = formatJSON(t, map[string]string{"name": name, "dir": dir, "script": script})
		}
	}

	var (
		writersWG sync.WaitGroup
		readersWG sync.WaitGroup
		start     = make(chan struct{})
		stop      = make(chan struct{})
		collected errorCollector
	)

	for w := 0; w < writers; w++ {
		w := w
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			<-start
			for k := 0; k < addsPerWriter; k++ {
				name := names[w*addsPerWriter+k]
				raw, perr := call(t, host, guard, stateRoot, "runtime-node.guard.add", paramsByName[name])
				if perr != nil {
					collected.addf("并发 guard.add(%s) 失败: code=%s msg=%s", name, perr.Code, perr.Message)
					continue
				}
				var spec nodeop.AppSpec
				if err := json.Unmarshal(raw, &spec); err != nil {
					collected.addf("并发 guard.add(%s) 结果解析失败: %v", name, err)
					continue
				}
				if spec.Name != name {
					collected.addf("并发 guard.add 返回名称=%q，期望 %q", spec.Name, name)
				}
			}
		}()
	}
	for r := 0; r < concurrentRead; r++ {
		r := r
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
				}
				raw, perr := call(t, host, guard, stateRoot, "runtime-node.guard.list", `{}`)
				if perr != nil {
					collected.addf("reader-%d guard.list 失败: code=%s msg=%s", r, perr.Code, perr.Message)
					return
				}
				var result nodeop.GuardListResult
				if err := json.Unmarshal(raw, &result); err != nil {
					collected.addf("reader-%d guard.list 解析失败: %v", r, err)
					return
				}
				if result.Count < 0 || result.Count > expectApps || result.Count != len(result.Apps) {
					collected.addf("reader-%d 看到非法应用数 %d/%d", r, result.Count, len(result.Apps))
					return
				}
			}
		}()
	}

	close(start)
	writersWG.Wait()
	close(stop)
	readersWG.Wait()

	if summary := collected.summary(); summary != "" {
		t.Fatalf("并发注册失败:\n%s", summary)
	}

	raw, perr := call(t, host, guard, stateRoot, "runtime-node.guard.list", `{}`)
	raw = requireNoError(t, "终态 guard.list", raw, perr)
	final := decodeResult[nodeop.GuardListResult](t, "终态 guard.list", raw)
	if final.Count != expectApps || len(final.Apps) != expectApps {
		t.Fatalf("终态应用数=%d/%d，期望 %d", final.Count, len(final.Apps), expectApps)
	}
	apps, ok := readAppsFile(t, stateRoot)
	if !ok || len(apps) != expectApps {
		t.Fatalf("注册表应有 %d 条，实际 %d（ok=%v）", expectApps, len(apps), ok)
	}
	seen := map[string]bool{}
	for i, app := range apps {
		if seen[app.Name] {
			t.Fatalf("注册表出现重复名称 %q", app.Name)
		}
		seen[app.Name] = true
		if i > 0 && apps[i-1].Name >= app.Name {
			t.Fatalf("注册表未按名称排序: %q >= %q", apps[i-1].Name, app.Name)
		}
	}
	if got := io.spawnCount(); got != 0 {
		t.Fatalf("注册不应拉起进程，实际 Spawn %d 次", got)
	}
	assertNoTempResidue(t, filepath.Join(stateRoot, nodeop.GuardStateDir))
}

// TestBoundaryConcurrencyRegistryVisibility 断言并发读者永远读不到半截 apps.json。
func TestBoundaryConcurrencyRegistryVisibility(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	guard, _, _ := newGuard(stateRoot)
	host := newFakeHost()
	dirA, script := newAppDir(t, stateRoot, "a")
	dirB, _ := newAppDir(t, stateRoot, "b")
	realA, err := filepath.EvalSymlinks(dirA)
	if err != nil {
		t.Fatalf("解析目录 A 失败: %v", err)
	}
	realB, err := filepath.EvalSymlinks(dirB)
	if err != nil {
		t.Fatalf("解析目录 B 失败: %v", err)
	}
	appsPath := filepath.Join(stateRoot, nodeop.GuardStateDir, nodeop.GuardAppsFile)

	// 初始化一条记录，避免读者把"首写前的 ENOENT"当成结论。
	raw, perr := call(t, host, guard, stateRoot, "runtime-node.guard.add",
		formatJSON(t, map[string]string{"name": "flip", "dir": dirA, "script": script}))
	requireNoError(t, "初始化 flip", raw, perr)

	const (
		writes  = 200
		readers = 4
	)
	// 预编码 200 次写参数（goroutine 内不用 Fatal helper）。
	writeParams := make([]string, writes)
	for i := range writeParams {
		target := dirA
		if i%2 == 0 {
			target = dirB
		}
		writeParams[i] = formatJSON(t, map[string]string{"name": "flip", "dir": target, "script": script})
	}

	var (
		readerWG  sync.WaitGroup
		stop      = make(chan struct{})
		collected errorCollector
		mu        sync.Mutex
		observed  int
	)
	for r := 0; r < readers; r++ {
		r := r
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				payload, readErr := os.ReadFile(appsPath)
				if readErr != nil {
					collected.addf("reader-%d 读 apps.json 失败: %v", r, readErr)
					return
				}
				var file struct {
					Apps []struct {
						Name string `json:"name"`
						Dir  string `json:"dir"`
					} `json:"apps"`
				}
				if err := json.Unmarshal(payload, &file); err != nil {
					collected.addf("reader-%d 读到非完整 JSON（原子写被破坏）: %v", r, err)
					return
				}
				if len(file.Apps) != 1 || file.Apps[0].Name != "flip" {
					collected.addf("reader-%d 读到非法注册表: %+v", r, file.Apps)
					return
				}
				if file.Apps[0].Dir != realA && file.Apps[0].Dir != realB {
					collected.addf("reader-%d 读到撕裂内容 dir=%q", r, file.Apps[0].Dir)
					return
				}
				mu.Lock()
				observed++
				mu.Unlock()
			}
		}()
	}

	for i := 0; i < writes; i++ {
		if _, perr := call(t, host, guard, stateRoot, "runtime-node.guard.add", writeParams[i]); perr != nil {
			close(stop)
			readerWG.Wait()
			t.Fatalf("第 %d 次替换失败: code=%s msg=%s", i, perr.Code, perr.Message)
		}
	}
	close(stop)
	readerWG.Wait()

	if summary := collected.summary(); summary != "" {
		t.Fatalf("并发可见性失败:\n%s", summary)
	}
	mu.Lock()
	seen := observed
	mu.Unlock()
	if seen == 0 {
		t.Fatal("并发读者一次都没读到注册表，断言没有真正执行")
	}
	apps, ok := readAppsFile(t, stateRoot)
	if !ok || len(apps) != 1 {
		t.Fatalf("终态注册表异常: %+v", apps)
	}
	// 循环最后一次 i=writes-1（奇数）→ dirA；writes=200 时最后一次是 i=199 → dirA。
	realLast := realA
	if (writes-1)%2 == 0 {
		realLast = realB
	}
	if apps[0].Dir != realLast {
		t.Fatalf("终态 dir=%q，期望最后一次写入 %q", apps[0].Dir, realLast)
	}
	assertNoTempResidue(t, filepath.Join(stateRoot, nodeop.GuardStateDir))
	t.Logf("并发可见性观察次数=%d，替换=%d", seen, writes)
}

// TestBoundaryConcurrencyPinVisibility 断言并发读 pin 文件永远拿到完整合法版本，终态等于末次写入。
func TestBoundaryConcurrencyPinVisibility(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	host := newFakeHost()
	host.versions = nodeop.VersionsResult{
		Versions: []nodeop.NodeVersion{
			{Version: testVersion, Path: "/fake/node-20", Source: nodeop.SourcePath, IsDefault: true},
			{Version: "18.19.0", Path: "/fake/node-18", Source: nodeop.SourceNVM},
		},
		DefaultVersion: testVersion,
	}
	versions := []string{testVersion, "18.19.0"}
	pinPath := filepath.Join(stateRoot, nodeop.PinFileName)

	const writes = 100
	writeParams := make([]string, writes)
	for i := range writeParams {
		writeParams[i] = fmt.Sprintf(`{"version":%q}`, versions[i%len(versions)])
	}

	var (
		readerWG  sync.WaitGroup
		stop      = make(chan struct{})
		collected errorCollector
		mu        sync.Mutex
		observed  int
	)
	for r := 0; r < 4; r++ {
		r := r
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				payload, readErr := os.ReadFile(pinPath)
				if readErr != nil {
					if os.IsNotExist(readErr) {
						continue
					}
					collected.addf("reader-%d 读 pin 失败: %v", r, readErr)
					return
				}
				var pin struct {
					Version string `json:"version"`
					Path    string `json:"path"`
				}
				if err := json.Unmarshal(payload, &pin); err != nil {
					collected.addf("reader-%d 读到非完整 pin JSON: %v", r, err)
					return
				}
				if pin.Version != testVersion && pin.Version != "18.19.0" {
					collected.addf("reader-%d 读到非法版本 %q", r, pin.Version)
					return
				}
				mu.Lock()
				observed++
				mu.Unlock()
			}
		}()
	}

	last := ""
	for i := 0; i < writes; i++ {
		last = versions[i%len(versions)]
		if _, perr := call(t, host, nil, stateRoot, "runtime-node.use", writeParams[i]); perr != nil {
			close(stop)
			readerWG.Wait()
			t.Fatalf("第 %d 次 use 失败: code=%s msg=%s", i, perr.Code, perr.Message)
		}
	}
	close(stop)
	readerWG.Wait()

	if summary := collected.summary(); summary != "" {
		t.Fatalf("并发 pin 可见性失败:\n%s", summary)
	}
	mu.Lock()
	seen := observed
	mu.Unlock()
	if seen == 0 {
		t.Fatal("并发读者一次都没读到 pin 文件，断言没有真正执行")
	}
	if version, ok := readPinFile(t, stateRoot); !ok || version != last {
		t.Fatalf("终态 pin version=%q ok=%v，期望 %q", version, ok, last)
	}
	assertNoTempResidue(t, stateRoot)
}

// TestBoundaryConcurrencyReadOnlyCalls 断言只读方法在共享执行面上并发调用全部成功且结果一致。
func TestBoundaryConcurrencyReadOnlyCalls(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	host := guiHostWithVersions()
	guard, _, _ := newGuard(stateRoot)

	const (
		workers = 32
		rounds  = 25
	)
	var (
		wg        sync.WaitGroup
		collected errorCollector
	)
	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				raw, perr := call(t, host, guard, stateRoot, "runtime-node.versions", `{}`)
				if perr != nil {
					collected.addf("worker-%d 第 %d 次 versions 失败: code=%s msg=%s", w, i, perr.Code, perr.Message)
					return
				}
				var result nodeop.VersionsResult
				if err := json.Unmarshal(raw, &result); err != nil {
					collected.addf("worker-%d 第 %d 次结果解析失败: %v", w, i, err)
					return
				}
				if result.Count != 1 || len(result.Versions) != 1 || result.Versions[0].Version != testVersion {
					collected.addf("worker-%d 第 %d 次结果异常: %+v", w, i, result)
					return
				}
			}
		}()
	}
	wg.Wait()
	if summary := collected.summary(); summary != "" {
		t.Fatalf("并发只读调用失败:\n%s", summary)
	}
	if got, want := host.count("Versions"), workers*rounds; got != want {
		t.Fatalf("Versions 调用次数=%d，期望 %d", got, want)
	}
	dirIsEmpty(t, stateRoot)
}

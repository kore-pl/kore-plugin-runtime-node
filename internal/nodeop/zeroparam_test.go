package nodeop

import (
	"encoding/json"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// zeroParamRecordingExecutor 复用本仓已有的 stubExecutor 假执行面，只覆盖 Versions
// 以记录执行面是否被真正触达；其余 Executor 方法由嵌入的 stubExecutor 提供。
// 全程不建连、不执行命令、不读真实 PATH、不碰宿主文件 / 网络 / root（G-29）。
type zeroParamRecordingExecutor struct {
	stubExecutor
	versionsCalls int
}

var _ Executor = (*zeroParamRecordingExecutor)(nil)

func (r *zeroParamRecordingExecutor) Versions() (VersionsResult, error) {
	r.versionsCalls++
	return r.versions, r.versionsErr
}

// TestVersionsZeroParamNotInvalid 是 G-33 判据 A1（写操作零参数不得返回 E_INVALID）的
// in-process 回归证明。
//
// 诚实口径（为什么不测"写方法"）：runtime-node 是纯只读检测插件——main.go 明确写
// "检测与只读管理方法面"，五个真实方法 versions / info / projects / doctor / paths
// 全部只读，没有任何写方法、config.set 或 mutate 能力；methods_test.go 里出现的
// allocatePort / exec 根本不在 businessVerb 白名单内（真实调用只会返回 E_NOTFOUND）。
// 因此本插件不存在"零参数写操作"这个字面对象。若硬造一个写目标（例如猜一个端口去
// 分配、猜一个项目去执行），那才是替用户编造没要求的目标，属于 UX 事故；本用例不这么做。
//
// 它选择插件的主行动入口 runtime-node.versions：该方法契约上不需要任何入参
// （versionsParams 是 struct{}，零字段），是本插件最诚实的最小输入。
// 关于"零参数"的准确说法：协议 strictUnmarshal 要求 params 是 JSON 对象，省略整个
// params 会被判 E_INVALID —— 那是协议形状要求，不是业务必填参数；零字段空对象 {}
// 才是零参数在本插件唯一合法、最不可约的载体（与前端"点一下就检测"一致）。
//
// 为什么走 Call() 而不是 dispatch()：dispatch() 把 exec 写死为 nil（真实宿主探测），
// 会读真实 PATH / 执行 node --version；internal/nodeop.Call() 接受 Executor 接口，
// 是本仓真实的入进程执行路径，注入记录型 fake 即可全程不碰真实系统状态。
//
// 断言三件事：① 执行面确实被走到（fake 记录到一次 Versions，且结果来自 fake 预置）；
// ② 结果不是 E_INVALID（A1 本体，允许 success / E_NEED_ROOT / E_UNAVAILABLE /
// E_CONFIRM_REQUIRED，本用例 fake 稳定返回 success）；③ 结果如实反映 fake 的返回。
func TestVersionsZeroParamNotInvalid(t *testing.T) {
	exec := &zeroParamRecordingExecutor{
		stubExecutor: stubExecutor{versions: VersionsResult{
			Versions: []NodeVersion{{
				Version: "20.11.1", Path: "/fake/node", Source: SourcePath,
			}},
		}},
	}

	// 真正的零参数（零字段对象）：没有任何业务字段，与用户"不填任何参数"一致。
	raw, perr := Call("runtime-node.versions", json.RawMessage(`{}`), "", exec)

	// ① 执行面必须真的被调用，证明到达执行路径而非在参数校验处被挡回。
	if exec.versionsCalls != 1 {
		t.Fatalf("versions 执行面调用次数=%d，期望 1（若参数校验提前挡回则未到达执行面）", exec.versionsCalls)
	}

	// ② A1 本体：零参数输入不得返回 E_INVALID。
	if perr != nil && perr.Code == pluginapi.E_INVALID {
		t.Fatalf("A1 违规：零参数 runtime-node.versions 返回 E_INVALID: %s", perr.Message)
	}
	if perr != nil {
		t.Fatalf("fake 路径下不应出现协议错误，实际 code=%s message=%s", perr.Code, perr.Message)
	}

	// ③ 结果如实来自 fake 预置（callVersions 重算 Count），证明执行面返回值被透传。
	var result VersionsResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析零参数结果失败: %v (%s)", err, raw)
	}
	if result.Count != 1 || len(result.Versions) != 1 || result.Versions[0].Version != "20.11.1" {
		t.Fatalf("零参数结果不符合 fake 预置: %+v", result)
	}
}

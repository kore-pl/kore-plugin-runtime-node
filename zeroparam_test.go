package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-node/internal/nodeop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestUseZeroParamWriteClearsPin 是 G-33 判据 A1 的 in-process 真跑证明：
// 零可选参数的真实写操作 runtime-node.use 不得返回 E_INVALID。
//
// 选方法的依据：info.json.method_capabilities 把 runtime-node.use 声明为
// system:admin（真实写方法，落盘 <state>/default-version.json），testConfig()
// 的插件级 capabilities 也含 system:admin。use 的 version 是可选字段，空对象
// 表示「清除钉住、恢复跟随 PATH」——这是产品文档明确的最小真实入参，不需要
// 凭空猜一个版本或目标（README「runtime-node.use {version?}」）。
//
// 替身与写域：复用本仓已有的 testConfig / testLogger，只把 cfg.root 改到
// t.TempDir()，dispatch() 仍走真实方法分发（nodeop.Call）；不建连、不联网、
// 不读宿主状态目录、不调用提权通道、不需要 root（G-29 / G-31）。
//
// 执行面证据：先预置一个钉住文件，调用后它必须消失，且结果带 cleared=true；
// 只有 callUse→clearPin 这条写执行路径会删文件（参数校验挡回时不会），
// 因此这不是「校验失败后的假成功」。末尾负对照证明 E_INVALID 确实可达。
func TestUseZeroParamWriteClearsPin(t *testing.T) {
	// 契约核对：被测方法确实是 info.json 声明的 system:admin 写方法。
	var info struct {
		MethodCapabilities map[string]string `json:"method_capabilities"`
	}
	infoRaw, err := os.ReadFile("info.json")
	if err != nil {
		t.Fatalf("读 info.json 失败: %v", err)
	}
	if err := json.Unmarshal(infoRaw, &info); err != nil {
		t.Fatalf("解析 info.json 失败: %v", err)
	}
	if capability := info.MethodCapabilities["runtime-node.use"]; capability != "system:admin" {
		t.Fatalf("runtime-node.use 能力=%q，期望 system:admin（不是写方法则本用例失去意义）", capability)
	}

	// 隔离状态目录：钉住文件只落在 t.TempDir()，不碰宿主文件与运行态。
	stateRoot := t.TempDir()
	pinPath := filepath.Join(stateRoot, nodeop.PinFileName)
	seedPin := func() {
		t.Helper()
		data := []byte(`{"version":"20.11.1","path":"/fake/node/bin/node","bin_dir":"/fake/node/bin"}`)
		if err := os.WriteFile(pinPath, data, 0o640); err != nil {
			t.Fatalf("预置钉住文件失败: %v", err)
		}
	}
	seedPin()

	cfg := testConfig()
	cfg.root = stateRoot
	logger := testLogger()
	callUse := func(params string) *pluginapi.Response {
		t.Helper()
		req := &pluginapi.Request{
			Type: pluginapi.TypeRequest, ID: "a1", ReqID: "a1-runtime-node",
			Method: "runtime-node.use", Params: json.RawMessage(params),
		}
		resp, shutdown := dispatch(req, cfg, logger)
		if shutdown {
			t.Fatal("runtime-node.use 不应触发 shutdown")
		}
		if resp == nil {
			t.Fatal("dispatch 返回空响应")
		}
		return resp
	}

	// 真正的最小真实入参：零字段对象，不填 version，不编造目标版本。
	resp := callUse(`{}`)
	if resp.Error != nil {
		switch resp.Error.Code {
		case pluginapi.E_INVALID:
			t.Fatalf("A1 违规：零参数 runtime-node.use 返回 E_INVALID: %s", resp.Error.Message)
		case pluginapi.E_NEED_ROOT, "E_UNAVAILABLE", "E_CONFIRM_REQUIRED":
			t.Logf("G-33 A1 环境性允许结局（原文）: %s", resp.Error.Error())
			return
		default:
			t.Fatalf("零参数写操作意外错误: %s", resp.Error.Error())
		}
	}

	// ① 执行面真被走到：钉住文件被 clearPin 删除（仅写执行路径有此副作用）。
	if _, err := os.Stat(pinPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("钉住文件仍存在（stat err=%v），说明未到达写执行面", err)
	}

	// ② 结果来自执行面，而非参数校验的假成功。
	var result struct {
		Cleared bool   `json:"cleared"`
		Hint    string `json:"hint"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("解析零参数写结果失败: %v（%s）", err, resp.Result)
	}
	if !result.Cleared || result.Hint == "" {
		t.Fatalf("零参数清除钉住结果不符合契约: %s", resp.Result)
	}

	// ③ 负对照：非法形状确实被 E_INVALID 挡回，且不会碰到写执行面。
	seedPin()
	bad := callUse(`{"version":123}`)
	if bad.Error == nil || bad.Error.Code != pluginapi.E_INVALID {
		t.Fatalf("非法形状应返回 E_INVALID，实际 %+v", bad.Error)
	}
	if _, err := os.Stat(pinPath); err != nil {
		t.Fatalf("E_INVALID 挡回时不应执行写操作，钉住文件却消失了: %v", err)
	}
}

package aihub

// 审批：拒绝时带 reason —— resolved 帧回显 reason，工具/模型收到拒绝原因；
// 路由对齐 App（{sessionId,rpcId,approvalId,outcome,reason?}）与 DSH（accepted:true）。

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestApprovalRejectWithReason(t *testing.T) {
	frames := make(chan map[string]any, 8)
	b := NewApprovalBroker(func(sid string, raw []byte) { frames <- decodeFrame(t, raw) })
	done := make(chan error, 1)
	go func() {
		_, err := b.Request(context.Background(), "s1", "shell", "echo hi")
		done <- err
	}()
	var req map[string]any
	select {
	case req = <-frames:
	case <-time.After(time.Second):
		t.Fatal("没收到 approval/requested 帧")
	}
	rpc, _ := req["rpcId"].(string)
	approvalID, _ := req["approvalId"].(string)
	// sessionId/approvalId 不匹配 → 拒绝（不结算）
	if err := b.Resolve(rpc, "other", approvalID, "rejected", "x"); err == nil {
		t.Error("sessionId 不匹配应拒绝")
	}
	if err := b.Resolve(rpc, "s1", "bad-approval", "rejected", "x"); err == nil {
		t.Error("approvalId 不匹配应拒绝")
	}
	// 正常拒绝 + 理由（别名 'reject' 也接受）
	if err := b.Resolve(rpc, "s1", approvalID, "rejected", "不要执行这条命令"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "不要执行这条命令") {
			t.Fatalf("拒绝理由应回传给调用方（模型），实得 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Request 没有返回")
	}
	select {
	case res := <-frames:
		if res["type"] != "approval/resolved" {
			t.Fatalf("resolved 帧 = %v", res)
		}
		if res["outcome"] != "rejected" || res["reason"] != "不要执行这条命令" {
			t.Errorf("resolved 应带 outcome=rejected 与 reason: %v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("没收到 approval/resolved 帧")
	}
}

// TestApprovalRespondRouteWithReason：App 的实际 payload
// {sessionId,rpcId,approvalId,outcome:"rejected",reason} → {ok:true,accepted:true}；
// 拒绝理由经 tool 结果进入模型（由 broker 返回的 error 体现）。
func TestApprovalRespondRouteWithReason(t *testing.T) {
	srv, _ := newTestServer(t)
	client := newTestClient(t, srv)
	client.pair()
	frames := make(chan map[string]any, 8)
	srv.Approvals = NewApprovalBroker(func(sid string, raw []byte) { frames <- decodeFrame(t, raw) })
	done := make(chan error, 1)
	go func() {
		_, err := srv.Approvals.Request(context.Background(), "s1", "shell", "命令: echo x")
		done <- err
	}()
	req := <-frames
	rpc, _ := req["rpcId"].(string)
	approvalID, _ := req["approvalId"].(string)
	// 非法的 outcome
	_, body := client.call("POST", "approval/respond", "", map[string]any{
		"sessionId": "s1", "rpcId": rpc, "approvalId": approvalID, "outcome": "bogus",
	})
	if body["ok"] != false {
		t.Fatalf("非法 outcome 应拒绝: %v", body)
	}
	// App 形态：拒绝 + 理由；outcome 用别名 'reject' 也归一化
	_, body = client.call("POST", "approval/respond", "", map[string]any{
		"sessionId": "s1", "rpcId": rpc, "approvalId": approvalID,
		"outcome": "reject", "reason": "  不要执行  ",
	})
	if body["ok"] != true || body["accepted"] != true {
		t.Fatalf("拒绝响应 = %v, want {ok:true,accepted:true}", body)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "不要执行") {
			t.Fatalf("模型应收到拒绝理由: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Request 没有返回")
	}
	select {
	case res := <-frames:
		if res["type"] != "approval/resolved" || res["reason"] != "不要执行" {
			t.Errorf("resolved = %v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("没收到 resolved 帧")
	}
	// 重复回答 → not-pending（DSH 409 语义）
	_, body = client.call("POST", "approval/respond", "", map[string]any{
		"sessionId": "s1", "rpcId": rpc, "approvalId": approvalID, "outcome": "rejected",
	})
	if body["ok"] != false {
		t.Errorf("重复回答应失败: %v", body)
	}
}

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/weibaohui/k8m/pkg/constants"
	"github.com/weibaohui/k8m/pkg/models"
	"github.com/weibaohui/kom/kom"
)

func kubeconfigForServer(server string) string {
	return "apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: " + server + "\n    insecure-skip-tls-verify: true\n  name: mock\ncontexts:\n- context:\n    cluster: mock\n    user: mock\n  name: mock\ncurrent-context: mock\nusers:\n- name: mock\n  user: {}\n"
}

func mockClusterAPI(t *testing.T, versionStatus int) (*httptest.Server, *int) {
	t.Helper()
	requests := 0
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/version" {
			w.WriteHeader(versionStatus)
			_ = json.NewEncoder(w).Encode(map[string]string{"major": "1", "minor": "31", "gitVersion": "v1.31.0"})
			return
		}
		if r.URL.Path == "/apis/apiextensions.k8s.io/v1/customresourcedefinitions" {
			_, _ = w.Write([]byte(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinitionList","metadata":{"resourceVersion":"1"},"items":[]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	return target, &requests
}

func TestUnregisterByClusterIDUpdatesClusterServiceState(t *testing.T) {
	clusterService := &clusterService{}
	clusterConfig := &ClusterConfig{
		FileName:             "mockcluster",
		ContextName:          "tlsattacker",
		ServerVersion:        "v1.31.0",
		ClusterConnectStatus: constants.ClusterConnectStatusConnected,
	}
	clusterService.clusterConfigs = []*ClusterConfig{clusterConfig}
	clusterID := clusterConfig.GetClusterID()

	if !clusterService.UnregisterByRootID(clusterID) {
		t.Fatal("集群应通过MD5或完整ID解析并注销")
	}
	if clusterService.GetClusterByID(clusterID).ClusterConnectStatus != constants.ClusterConnectStatusDisconnected {
		t.Fatalf("注销后集群状态应为 Disconnected，实际 %s", clusterService.GetClusterByID(clusterID).ClusterConnectStatus)
	}
	if clusterService.GetClusterByID(clusterID).ServerVersion != "" {
		t.Fatal("注销后不应继续报告集群版本")
	}
}

func TestRegisterKubeconfigByIDRetriesSameStateObject(t *testing.T) {
	kubeconfig := "apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: https://mock.invalid\n  name: mock\ncontexts:\n- context:\n    cluster: mock\n    user: mock\n  name: mock\ncurrent-context: mock\nusers:\n- name: mock\n  user: {}\n"
	clusterService := &clusterService{}
	attempts := 0
	clusterService.lookupIPFunc = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.168.10.10")}, nil
	}
	clusterService.registerClusterFunc = func(clusterConfig *ClusterConfig) (bool, error) {
		attempts++
		if attempts == 1 {
			clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusFailed
			clusterConfig.Err = "first attempt failed"
			return false, errors.New("first attempt failed")
		}
		clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusConnected
		clusterConfig.Err = ""
		return true, nil
	}

	first, err := clusterService.RegisterKubeconfigByID("prod", kubeconfig)
	if err == nil || first.ClusterConnectStatus != constants.ClusterConnectStatusFailed {
		t.Fatalf("首次注册应失败并保留失败状态: config=%#v err=%v", first, err)
	}

	second, err := clusterService.RegisterKubeconfigByID("prod", kubeconfig)
	if err != nil {
		t.Fatalf("重试注册失败: %v", err)
	}
	if first != second {
		t.Fatalf("重试必须复用同一个 ClusterConfig 状态对象: first=%p second=%p", first, second)
	}
	if second.ClusterConnectStatus != constants.ClusterConnectStatusConnected || second.Err != "" {
		t.Fatalf("重试成功后状态不一致: %#v", second)
	}
	if second.Source != ClusterConfigSourceMCP {
		t.Fatalf("MCP临时配置不应标记为DB来源，实际 %s", second.Source)
	}
}

func TestDBScanKeepsTemporaryMCPClusters(t *testing.T) {
	mcpCluster := &ClusterConfig{
		FileName:             "mcp",
		ContextName:          "mock",
		Server:               "https://mcp.invalid",
		ClusterConnectStatus: constants.ClusterConnectStatusConnected,
		Source:               ClusterConfigSourceMCP,
	}
	dbCluster := &ClusterConfig{
		FileName:             "db",
		ContextName:          "mock",
		Server:               "https://db.invalid",
		ClusterConnectStatus: constants.ClusterConnectStatusConnected,
		Source:               ClusterConfigSourceDB,
	}
	clusterService := &clusterService{clusterConfigs: []*ClusterConfig{mcpCluster, dbCluster}}

	clusterService.scanClustersInDB(nil)

	if len(clusterService.clusterConfigs) != 1 || clusterService.clusterConfigs[0] != mcpCluster {
		t.Fatalf("DB扫描应保留MCP临时配置并移除缺失的DB配置: %#v", clusterService.clusterConfigs)
	}
	if mcpCluster.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatal("DB扫描不应断开MCP临时配置")
	}
}

func TestDBScanRemovesMultipleMissingDBClustersWithoutShiftingIndexes(t *testing.T) {
	db1 := &ClusterConfig{FileName: "db-1", ContextName: "ctx", Server: "https://db1.invalid", Source: ClusterConfigSourceDB, ClusterConnectStatus: constants.ClusterConnectStatusConnected}
	db2 := &ClusterConfig{FileName: "db-2", ContextName: "ctx", Server: "https://db2.invalid", Source: ClusterConfigSourceDB, ClusterConnectStatus: constants.ClusterConnectStatusConnected}
	mcp := &ClusterConfig{FileName: "mcp", ContextName: "ctx", Server: "https://mcp.invalid", Source: ClusterConfigSourceMCP, ClusterConnectStatus: constants.ClusterConnectStatusConnected}
	retainedDB := &ClusterConfig{FileName: "db-3", ContextName: "ctx", UserName: "user", ClusterName: "mock", Server: "https://db3.invalid", Source: ClusterConfigSourceDB, ClusterConnectStatus: constants.ClusterConnectStatusConnected}
	clusterService := &clusterService{clusterConfigs: []*ClusterConfig{db1, db2, mcp, retainedDB}}
	list := []*models.KubeConfig{{Server: retainedDB.Server, User: "user", Cluster: "mock", Content: ""}}

	clusterService.scanClustersInDB(list)
	t.Logf("after scan db1=%s db2=%s ids=%#v", db1.ClusterConnectStatus, db2.ClusterConnectStatus, []string{db1.GetClusterID(), db2.GetClusterID()})

	if len(clusterService.clusterConfigs) != 2 || clusterService.clusterConfigs[0] != mcp || clusterService.clusterConfigs[1] != retainedDB {
		t.Fatalf("DB扫描应按过滤结果保留配置，实际: %#v", clusterService.clusterConfigs)
	}
	if db1.ClusterConnectStatus != constants.ClusterConnectStatusDisconnected || db2.ClusterConnectStatus != constants.ClusterConnectStatusDisconnected {
		t.Fatalf("缺失DB配置都应断开: db1=%s db2=%s", db1.ClusterConnectStatus, db2.ClusterConnectStatus)
	}
	if mcp.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatal("连续删除不得影响MCP连接")
	}
}

func TestDBScanCannotOverwriteSameIDMCPConfig(t *testing.T) {
	mcpConfig := &ClusterConfig{
		FileName:             "prod",
		ContextName:          "ctx",
		Server:               "https://mcp.invalid",
		ClusterConnectStatus: constants.ClusterConnectStatusConnected,
		Source:               ClusterConfigSourceMCP,
	}
	clusterService := &clusterService{clusterConfigs: []*ClusterConfig{mcpConfig}}
	dbConfig := &models.KubeConfig{
		ID:      1,
		Server:  "https://database.invalid",
		User:    "user",
		Cluster: "mock",
		Content: kubeconfigForServer("https://database.invalid"),
	}

	clusterService.scanClustersInDB([]*models.KubeConfig{dbConfig})

	if len(clusterService.clusterConfigs) != 1 || clusterService.clusterConfigs[0] != mcpConfig {
		t.Fatalf("DB扫描不得新增覆盖MCP的重复集群: %#v", clusterService.clusterConfigs)
	}
	if mcpConfig.Source != ClusterConfigSourceMCP || mcpConfig.Server != "https://mcp.invalid" || mcpConfig.kubeConfig != nil {
		t.Fatalf("同ID DB配置不得覆盖MCP状态: %#v", mcpConfig)
	}
}

func TestExplicitUpdateRejectsCrossSourceIDConflict(t *testing.T) {
	existing := &ClusterConfig{
		FileName:             "shared",
		ContextName:          "ctx",
		Server:               "https://database.invalid",
		ClusterConnectStatus: constants.ClusterConnectStatusConnected,
		Source:               ClusterConfigSourceDB,
	}
	clusterService := &clusterService{clusterConfigs: []*ClusterConfig{existing}}
	incoming := &ClusterConfig{
		FileName:             "shared",
		ContextName:          "ctx",
		Server:               "https://mcp.invalid",
		ClusterConnectStatus: constants.ClusterConnectStatusConnected,
		Source:               ClusterConfigSourceMCP,
	}

	updated, err := clusterService.replaceManagedCluster(incoming)
	if err == nil || !strings.Contains(err.Error(), "集群标识冲突") {
		t.Fatalf("跨来源同ID更新应拒绝: config=%#v err=%v", updated, err)
	}
	if clusterService.clusterConfigs[0] != existing || existing.Server != "https://database.invalid" || existing.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatalf("拒绝前不得断开或修改既有配置: %#v", existing)
	}
}

func TestRegisterKubeconfigValidatesResolvedOutboundTarget(t *testing.T) {
	clusterService := &clusterService{}
	clusterService.lookupIPFunc = func(ctx context.Context, host string) ([]net.IP, error) {
		if host == "private.cluster.internal" {
			return []net.IP{net.ParseIP("172.16.10.20")}, nil
		}
		if host == "metadata.cluster.internal" {
			return []net.IP{net.ParseIP("169.254.169.254")}, nil
		}
		return nil, fmt.Errorf("unexpected host %s", host)
	}
	var registered []*ClusterConfig
	clusterService.registerClusterFunc = func(clusterConfig *ClusterConfig) (bool, error) {
		registered = append(registered, clusterConfig)
		return true, nil
	}

	allowed, err := clusterService.RegisterKubeconfigByID("private", kubeconfigForServer("https://private.cluster.internal:6443"))
	if err != nil || len(registered) != 1 || registered[0] != allowed {
		t.Fatalf("RFC1918私有集群应允许注册: config=%#v err=%v", allowed, err)
	}

	target, requests := mockClusterAPI(t, http.StatusOK)
	rejected, err := clusterService.RegisterKubeconfigByID("loopback", kubeconfigForServer(target.URL))
	if err == nil || !strings.Contains(err.Error(), "不允许访问") {
		t.Fatalf("回环地址应拒绝: config=%#v err=%v", rejected, err)
	}
	if *requests != 0 {
		t.Fatalf("拒绝前不得访问目标，实际请求 %d 次", *requests)
	}

	rejected, err = clusterService.RegisterKubeconfigByID("metadata", kubeconfigForServer("https://metadata.cluster.internal"))
	if err == nil || !strings.Contains(err.Error(), "不允许的IP") {
		t.Fatalf("链路本地解析结果应拒绝: config=%#v err=%v", rejected, err)
	}
	rejected, err = clusterService.RegisterKubeconfigByID("plain", kubeconfigForServer("http://private.cluster.internal:6443"))
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("非法scheme应拒绝: config=%#v err=%v", rejected, err)
	}
}

func replaceRealKomCluster(t *testing.T, clusterService *clusterService, clusterID, server string) *ClusterConfig {
	t.Helper()
	config := &ClusterConfig{
		FileName:             clusterID,
		ContextName:          "mock",
		Server:               server,
		kubeConfig:           []byte(kubeconfigForServer(server)),
		ClusterConnectStatus: constants.ClusterConnectStatusConnecting,
		Source:               ClusterConfigSourceMCP,
		Timeout:              2,
	}
	replaced, err := clusterService.replaceManagedCluster(config)
	if err != nil {
		t.Fatalf("注册集群 %s 失败: %v", server, err)
	}
	return replaced
}

func TestConnectedClusterReplacementUpdatesRealKomClient(t *testing.T) {
	clusterID := fmt.Sprintf("replace-real-%d", time.Now().UnixNano())
	firstTarget, _ := mockClusterAPI(t, http.StatusOK)
	secondTarget, secondRequests := mockClusterAPI(t, http.StatusOK)
	clusterService := &clusterService{}
	t.Cleanup(func() { kom.Clusters().RemoveClusterById(clusterID) })

	first := replaceRealKomCluster(t, clusterService, clusterID, firstTarget.URL)
	firstClient := kom.Clusters().GetClusterById(first.GetClusterID())
	if firstClient == nil || firstClient.Config.Host != firstTarget.URL {
		t.Fatalf("首次注册实际kom客户端应指向A: %#v", firstClient)
	}

	second := replaceRealKomCluster(t, clusterService, clusterID, secondTarget.URL)
	secondClient := kom.Clusters().GetClusterById(second.GetClusterID())
	if first != second {
		t.Fatalf("更新必须复用同一状态对象: first=%p second=%p", first, second)
	}
	if secondClient == nil || secondClient.Config.Host != secondTarget.URL {
		t.Fatalf("更新后实际kom客户端应指向B: %#v", secondClient)
	}
	if secondClient == firstClient {
		t.Fatal("更新必须替换实际kom客户端实例")
	}
	if second.Server != secondTarget.URL || second.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatalf("平台状态应同步指向B并保持连接: %#v", second)
	}
	if *secondRequests == 0 {
		t.Fatal("更新后应使用新kom客户端访问B")
	}
}

func TestConnectedClusterReplacementFailureRemovesOldKomClient(t *testing.T) {
	clusterID := fmt.Sprintf("replace-fail-%d", time.Now().UnixNano())
	firstTarget, _ := mockClusterAPI(t, http.StatusOK)
	failedTarget, _ := mockClusterAPI(t, http.StatusInternalServerError)
	clusterService := &clusterService{}
	t.Cleanup(func() { kom.Clusters().RemoveClusterById(clusterID) })

	first := replaceRealKomCluster(t, clusterService, clusterID, firstTarget.URL)
	if kom.Clusters().GetClusterById(first.GetClusterID()) == nil {
		t.Fatal("首次注册应存在实际kom客户端")
	}

	secondConfig := &ClusterConfig{
		FileName:             clusterID,
		ContextName:          "mock",
		Server:               failedTarget.URL,
		kubeConfig:           []byte(kubeconfigForServer(failedTarget.URL)),
		ClusterConnectStatus: constants.ClusterConnectStatusConnecting,
		Source:               ClusterConfigSourceMCP,
		Timeout:              2,
	}
	second, err := clusterService.replaceManagedCluster(secondConfig)
	if err == nil || second != first {
		t.Fatalf("失败更新应复用状态对象并返回错误: first=%p second=%p err=%v", first, second, err)
	}
	if kom.Clusters().GetClusterById(second.GetClusterID()) != nil {
		t.Fatal("更新失败后不得保留旧或新kom客户端")
	}
	if second.ClusterConnectStatus != constants.ClusterConnectStatusFailed || second.restConfig != nil || second.ServerVersion != "" {
		t.Fatalf("失败后连接状态应一致: %#v", second)
	}
}

func TestUnregisterByRootIDDisconnectsAllMatchingContexts(t *testing.T) {
	first := &ClusterConfig{FileName: "prod", ContextName: "a", ClusterConnectStatus: constants.ClusterConnectStatusConnected}
	second := &ClusterConfig{FileName: "prod", ContextName: "b", ClusterConnectStatus: constants.ClusterConnectStatusConnected}
	other := &ClusterConfig{FileName: "other", ContextName: "a", ClusterConnectStatus: constants.ClusterConnectStatusConnected}
	clusterService := &clusterService{clusterConfigs: []*ClusterConfig{first, second, other}}

	if !clusterService.UnregisterByRootID("prod") {
		t.Fatal("根ID注销应找到匹配配置")
	}
	if first.ClusterConnectStatus != constants.ClusterConnectStatusDisconnected || second.ClusterConnectStatus != constants.ClusterConnectStatusDisconnected {
		t.Fatalf("根ID注销应断开全部匹配context: first=%s second=%s", first.ClusterConnectStatus, second.ClusterConnectStatus)
	}
	if other.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatal("根ID注销不应影响其他集群")
	}
}

func TestLoadRestConfigReturnsRESTParseErrorWithoutPanic(t *testing.T) {
	kubeconfig := "apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: https://mock.invalid\n    proxy-url: ftp://proxy.invalid\n    insecure-skip-tls-verify: true\n  name: mock\ncontexts:\n- context:\n    cluster: mock\n    user: mock\n  name: mock\ncurrent-context: mock\nusers:\n- name: mock\n  user: {}\n"
	clusterConfig := &ClusterConfig{FileName: "mock", ContextName: "mock", kubeConfig: []byte(kubeconfig)}
	clusterService := &clusterService{}

	err := clusterService.LoadRestConfig(clusterConfig)
	if err == nil {
		t.Fatal("REST配置解析错误应返回错误")
	}
	if clusterConfig.GetRestConfig() != nil {
		t.Fatal("解析失败时不应保留REST配置")
	}
	if clusterConfig.ClusterConnectStatus != constants.ClusterConnectStatusFailed || !strings.Contains(clusterConfig.Err, "proxy") {
		t.Fatalf("解析失败状态不正确: %#v", clusterConfig)
	}
}

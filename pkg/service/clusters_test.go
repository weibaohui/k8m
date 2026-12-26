package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/weibaohui/k8m/pkg/constants"
)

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

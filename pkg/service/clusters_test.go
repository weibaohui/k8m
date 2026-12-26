package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/duke-git/lancet/v2/slice"
	"github.com/weibaohui/k8m/pkg/constants"
	"github.com/weibaohui/k8m/pkg/models"
	"github.com/weibaohui/kom/kom"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
)

type fakeWatcher struct {
	stopCalls int
}

func (watcher *fakeWatcher) Stop() {
	watcher.stopCalls++
}

func (watcher *fakeWatcher) ResultChan() <-chan watch.Event {
	events := make(chan watch.Event)
	close(events)
	return events
}

func ptrTo[T any](value T) *T {
	return &value
}

func kubeconfigForServer(server string) string {
	return kubeconfigForServerWithProxy(server, "")
}

func kubeconfigForServerWithProxy(server, proxyURL string) string {
	proxyLine := ""
	if proxyURL != "" {
		proxyLine = "\n    proxy-url: " + proxyURL
	}
	return "apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: " + server + proxyLine + "\n    insecure-skip-tls-verify: true\n  name: mock\ncontexts:\n- context:\n    cluster: mock\n    user: mock\n  name: mock\ncurrent-context: mock\nusers:\n- name: mock\n  user: {}\n"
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

func approvedTargetFromURL(t *testing.T, targetURL string, ip net.IP) *approvedClusterTarget {
	t.Helper()
	parsed, err := url.Parse(targetURL)
	if err != nil {
		t.Fatalf("解析测试目标失败: %v", err)
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	return &approvedClusterTarget{Host: parsed.Hostname(), Port: port, IP: ip}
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
		ContextName:          "mock",
		Server:               "https://mcp.invalid",
		ClusterConnectStatus: constants.ClusterConnectStatusConnected,
		Source:               ClusterConfigSourceMCP,
	}
	clusterService := &clusterService{clusterConfigs: []*ClusterConfig{mcpConfig}}
	dbConfig := &models.KubeConfig{
		ID:          1,
		DisplayName: "prod",
		Server:      "https://database.invalid",
		User:        "mock",
		Cluster:     "mock",
		Content:     kubeconfigForServer("https://database.invalid"),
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
	parsed, parseErr := url.Parse(server)
	if parseErr != nil {
		t.Fatalf("解析测试集群地址失败: %v", parseErr)
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	config.approvedTarget = &approvedClusterTarget{Host: parsed.Hostname(), Port: port, IP: net.ParseIP("127.0.0.1")}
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

func TestMCPRegistrationRejectsKubeconfigProxy(t *testing.T) {
	clusterService := &clusterService{}
	clusterService.lookupIPFunc = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("172.16.10.30")}, nil
	}
	clusterService.registerClusterFunc = func(clusterConfig *ClusterConfig) (bool, error) {
		t.Errorf("拒绝proxy前不应注册集群: %#v", clusterConfig)
		return false, errors.New("unexpected registration")
	}

	registered, err := clusterService.RegisterKubeconfigByID(
		"proxy",
		kubeconfigForServerWithProxy("https://private.cluster.internal:6443", "http://127.0.0.1:8080"),
	)
	if err == nil || !strings.Contains(err.Error(), "proxy-url") {
		t.Fatalf("MCP注册应拒绝kubeconfig代理: config=%#v err=%v", registered, err)
	}
}

func TestMCPOutboundGuardRejectsRedirect(t *testing.T) {
	secondTarget, secondRequests := mockClusterAPI(t, http.StatusOK)
	firstRequests := 0
	firstTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstRequests++
		http.Redirect(w, r, secondTarget.URL+"/version", http.StatusFound)
	}))
	t.Cleanup(firstTarget.Close)

	clusterConfig := &ClusterConfig{
		FileName:             "redirect",
		ContextName:          "mock",
		Server:               firstTarget.URL,
		kubeConfig:           []byte(kubeconfigForServer(firstTarget.URL)),
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceMCP,
		approvedTarget:       approvedTargetFromURL(t, firstTarget.URL, net.ParseIP("127.0.0.1")),
	}
	clusterService := &clusterService{}

	err := clusterService.LoadRestConfig(clusterConfig)
	if err == nil || !strings.Contains(err.Error(), "超出已批准地址") {
		t.Fatalf("302 redirect应被transport层拒绝: %#v err=%v", clusterConfig, err)
	}
	if firstRequests != 1 || *secondRequests != 0 {
		t.Fatalf("redirect不得访问新目标: first=%d second=%d", firstRequests, *secondRequests)
	}
	if clusterConfig.ClusterConnectStatus != constants.ClusterConnectStatusFailed {
		t.Fatalf("redirect失败状态不正确: %#v", clusterConfig)
	}
}

func TestMCPOutboundGuardPinsResolvedIPWithoutSecondDNSLookup(t *testing.T) {
	target, _ := mockClusterAPI(t, http.StatusOK)
	parsedTarget, err := url.Parse(target.URL)
	if err != nil {
		t.Fatalf("解析测试目标失败: %v", err)
	}
	server := "https://pinned.cluster.invalid:" + parsedTarget.Port()
	dnsLookups := 0
	clusterService := &clusterService{}
	clusterService.lookupIPFunc = func(ctx context.Context, host string) ([]net.IP, error) {
		dnsLookups++
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}
	clusterConfig := &ClusterConfig{
		FileName:             "pinned",
		ContextName:          "mock",
		Server:               server,
		kubeConfig:           []byte(kubeconfigForServer(server)),
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceMCP,
		approvedTarget: &approvedClusterTarget{
			Host: "pinned.cluster.invalid",
			Port: parsedTarget.Port(),
			IP:   net.ParseIP("127.0.0.1"),
		},
	}

	if err := clusterService.LoadRestConfig(clusterConfig); err != nil {
		t.Fatalf("固定IP拨号应成功: %v", err)
	}
	if clusterConfig.ServerVersion == "" {
		t.Fatal("固定IP连接应获取集群版本")
	}
	if dnsLookups != 0 {
		t.Fatalf("实际拨号不得再次解析DNS，实际 %d 次", dnsLookups)
	}
}

func TestSameIDReplacementUpdatesApprovedTarget(t *testing.T) {
	clusterID := fmt.Sprintf("approved-%d", time.Now().UnixNano())
	clusterService := &clusterService{}
	clusterService.lookupIPFunc = func(ctx context.Context, host string) ([]net.IP, error) {
		switch host {
		case "old.cluster.internal":
			return []net.IP{net.ParseIP("172.16.20.10")}, nil
		case "new.cluster.internal":
			return []net.IP{net.ParseIP("172.16.20.20")}, nil
		default:
			return nil, fmt.Errorf("unexpected host %s", host)
		}
	}
	clusterService.registerClusterFunc = func(clusterConfig *ClusterConfig) (bool, error) {
		clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusConnected
		clusterConfig.Err = ""
		return true, nil
	}

	first, err := clusterService.RegisterKubeconfigByID(clusterID, kubeconfigForServer("https://old.cluster.internal:6443"))
	if err != nil || first.approvedTarget == nil || first.approvedTarget.Host != "old.cluster.internal" || !first.approvedTarget.IP.Equal(net.ParseIP("172.16.20.10")) {
		t.Fatalf("首次注册目标不正确: config=%#v err=%v", first, err)
	}

	second, err := clusterService.RegisterKubeconfigByID(clusterID, kubeconfigForServer("https://new.cluster.internal:6443"))
	if err != nil || second != first {
		t.Fatalf("同ID不同Host替换应复用状态对象: first=%p second=%p err=%v", first, second, err)
	}
	if second.approvedTarget == nil || second.approvedTarget.Host != "new.cluster.internal" || !second.approvedTarget.IP.Equal(net.ParseIP("172.16.20.20")) {
		t.Fatalf("替换后approvedTarget应指向B: %#v", second.approvedTarget)
	}
}

func TestSameHostReplacementUpdatesDNSPinnedIP(t *testing.T) {
	clusterID := fmt.Sprintf("dns-refresh-%d", time.Now().UnixNano())
	clusterService := &clusterService{}
	lookups := 0
	clusterService.lookupIPFunc = func(ctx context.Context, host string) ([]net.IP, error) {
		if host != "shared.cluster.internal" {
			return nil, fmt.Errorf("unexpected host %s", host)
		}
		lookups++
		if lookups == 1 {
			return []net.IP{net.ParseIP("172.16.30.10")}, nil
		}
		return []net.IP{net.ParseIP("172.16.30.20")}, nil
	}
	clusterService.registerClusterFunc = func(clusterConfig *ClusterConfig) (bool, error) {
		clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusConnected
		clusterConfig.Err = ""
		return true, nil
	}

	first, err := clusterService.RegisterKubeconfigByID(clusterID, kubeconfigForServer("https://shared.cluster.internal:6443"))
	if err != nil || first.approvedTarget == nil || !first.approvedTarget.IP.Equal(net.ParseIP("172.16.30.10")) {
		t.Fatalf("首次DNS固定IP不正确: config=%#v err=%v", first, err)
	}

	second, err := clusterService.RegisterKubeconfigByID(clusterID, kubeconfigForServer("https://shared.cluster.internal:6443"))
	if err != nil || second != first {
		t.Fatalf("同Host重注册应复用状态对象: first=%p second=%p err=%v", first, second, err)
	}
	if second.approvedTarget == nil || !second.approvedTarget.IP.Equal(net.ParseIP("172.16.30.20")) {
		t.Fatalf("DNS变化后应更新固定IP: %#v", second.approvedTarget)
	}
}

func TestConnectedReplacementResetsWatcherLifecycle(t *testing.T) {
	clusterID := fmt.Sprintf("watcher-replace-%d", time.Now().UnixNano())
	firstTarget, _ := mockClusterAPI(t, http.StatusOK)
	secondTarget, _ := mockClusterAPI(t, http.StatusOK)
	clusterService := &clusterService{}
	t.Cleanup(func() { kom.Clusters().RemoveClusterById(clusterID) })

	first := replaceRealKomCluster(t, clusterService, clusterID, firstTarget.URL)
	oldWatcher := &fakeWatcher{}
	first.SetClusterWatchStarted("pod", oldWatcher)
	first.PodStatusAggregated = true
	first.NodeStatusAggregated = true
	first.PVCStatusAggregated = true
	first.PVStatusAggregated = true
	first.IngressStatusAggregated = true

	second := replaceRealKomCluster(t, clusterService, clusterID, secondTarget.URL)
	if first != second || second.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatalf("成功替换后状态不正确: first=%p second=%p config=%#v", first, second, second)
	}
	if oldWatcher.stopCalls != 1 {
		t.Fatalf("旧watcher应停止一次，实际 %d 次", oldWatcher.stopCalls)
	}
	for _, watchType := range []string{"pod", "node", "pvc", "pv", "ingress"} {
		if second.GetClusterWatchStatus(watchType) {
			t.Fatalf("%s watcher状态应允许重新启动", watchType)
		}
	}
	if second.PodStatusAggregated || second.NodeStatusAggregated || second.PVCStatusAggregated || second.PVStatusAggregated || second.IngressStatusAggregated {
		t.Fatalf("聚合状态应重建: %#v", second)
	}

	newWatcher := &fakeWatcher{}
	second.SetClusterWatchStarted("pod", newWatcher)
	if !second.GetClusterWatchStatus("pod") || newWatcher.stopCalls != 0 {
		t.Fatalf("替换成功后应可重新启动watcher: state=%t stopCalls=%d", second.GetClusterWatchStatus("pod"), newWatcher.stopCalls)
	}
}

func TestReplacementResetsClusterScopedLifecycleData(t *testing.T) {
	clusterID := fmt.Sprintf("lifecycle-%d", time.Now().UnixNano())
	otherID := fmt.Sprintf("lifecycle-other-%d", time.Now().UnixNano())
	pod := PodService()
	node := NodeService()
	pvc := PVCService()
	pv := PVService()
	ingress := IngressService()
	config := &ClusterConfig{FileName: clusterID, ContextName: "mock", kubeConfig: []byte(kubeconfigForServer("https://replacement.cluster.invalid"))}
	managedClusterID := config.GetClusterID()
	t.Cleanup(func() {
		pod.ResetLifecycleData(clusterID)
		pod.ResetLifecycleData(managedClusterID)
		pod.ResetLifecycleData(otherID)
		node.ResetLifecycleData(clusterID)
		node.ResetLifecycleData(managedClusterID)
		node.ResetLifecycleData(otherID)
		pvc.ResetLifecycleData(clusterID)
		pvc.ResetLifecycleData(managedClusterID)
		pvc.ResetLifecycleData(otherID)
		pv.ResetLifecycleData(clusterID)
		pv.ResetLifecycleData(managedClusterID)
		pv.ResetLifecycleData(otherID)
		ingress.ResetLifecycleData(clusterID)
		ingress.ResetLifecycleData(managedClusterID)
		ingress.ResetLifecycleData(otherID)
	})

	pod.lock.Lock()
	pod.CountList = append(pod.CountList,
		&StatusCount{ClusterName: managedClusterID, Namespace: "default", PodCount: 3},
		&StatusCount{ClusterName: otherID, Namespace: "default", PodCount: 1},
	)
	pod.lock.Unlock()
	pod.UpdatePodLabels(managedClusterID, "default", "old", map[string]string{"app": "old"})
	pod.UpdatePodLabels(managedClusterID, "default", "old", map[string]string{"app": "old"})
	pod.UpdatePodLabels(otherID, "default", "kept", map[string]string{"app": "kept"})
	node.UpdateNodeLabels(managedClusterID, "old-node", map[string]string{"zone": "old"})
	node.UpdateNodeLabels(managedClusterID, "old-node", map[string]string{"zone": "old"})
	node.UpdateNodeLabels(otherID, "kept-node", map[string]string{"zone": "kept"})
	pvc.IncreasePVCCount(managedClusterID, &corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptrTo("old")}})
	pvc.IncreasePVCCount(otherID, &corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptrTo("kept")}})
	pv.IncreasePVCount(managedClusterID, &corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{StorageClassName: "old"}})
	pv.IncreasePVCount(otherID, &corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{StorageClassName: "kept"}})
	ingress.IncreaseIngressCount(managedClusterID, &networkingv1.Ingress{Spec: networkingv1.IngressSpec{IngressClassName: ptrTo("old")}})
	ingress.IncreaseIngressCount(otherID, &networkingv1.Ingress{Spec: networkingv1.IngressSpec{IngressClassName: ptrTo("kept")}})

	config.kubeConfig = []byte(kubeconfigForServer("https://replacement.cluster.invalid"))
	config.approvedTarget = &approvedClusterTarget{Host: "replacement.cluster.invalid", Port: "443", IP: net.ParseIP("172.16.40.10")}
	config.resetWatchLifecycle()

	pod.lock.RLock()
	podCount := slice.CountBy(pod.CountList, func(index int, item *StatusCount) bool {
		return item.ClusterName == managedClusterID
	})
	otherPodCount := slice.CountBy(pod.CountList, func(index int, item *StatusCount) bool {
		return item.ClusterName == otherID
	})
	pod.lock.RUnlock()
	if podCount != 0 || otherPodCount != 1 {
		t.Fatalf("Pod聚合计数应只清理目标集群: target=%d other=%d", podCount, otherPodCount)
	}
	if len(pod.GetAllPodLabels(managedClusterID)) != 0 || len(pod.GetAllPodLabels(otherID)) != 1 {
		t.Fatalf("Pod标签应只清理目标集群: target=%#v other=%#v", pod.GetAllPodLabels(managedClusterID), pod.GetAllPodLabels(otherID))
	}
	if len(node.GetAllNodeLabels(managedClusterID)) != 0 || len(node.GetAllNodeLabels(otherID)) != 1 {
		t.Fatalf("Node标签应只清理目标集群: target=%#v other=%#v", node.GetAllNodeLabels(managedClusterID), node.GetAllNodeLabels(otherID))
	}
	if pvc.GetPVCCount(managedClusterID, "old") != 0 || pvc.GetPVCCount(otherID, "kept") != 1 {
		t.Fatalf("PVC计数应只清理目标集群: target=%d other=%d", pvc.GetPVCCount(managedClusterID, "old"), pvc.GetPVCCount(otherID, "kept"))
	}
	if pv.GetPVCount(managedClusterID, "old") != 0 || pv.GetPVCount(otherID, "kept") != 1 {
		t.Fatalf("PV计数应只清理目标集群: target=%d other=%d", pv.GetPVCount(managedClusterID, "old"), pv.GetPVCount(otherID, "kept"))
	}
	if ingress.GetIngressCount(managedClusterID, "old") != 0 || ingress.GetIngressCount(otherID, "kept") != 1 {
		t.Fatalf("Ingress计数应只清理目标集群: target=%d other=%d", ingress.GetIngressCount(managedClusterID, "old"), ingress.GetIngressCount(otherID, "kept"))
	}
	if config.approvedTarget != nil {
		t.Fatalf("断开生命周期应清除approvedTarget: %#v", config.approvedTarget)
	}
}

func TestPodAddedAfterLifecycleResetIsCountedOnce(t *testing.T) {
	clusterID := fmt.Sprintf("pod-reset-%d", time.Now().UnixNano())
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", ResourceVersion: "1"}, Spec: corev1.PodSpec{NodeName: "node-a"}}
	usage := &kom.ResourceUsageResult{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
	}

	podService := PodService()
	clusterConfig := &ClusterConfig{FileName: clusterID, ContextName: "mock"}
	managedClusterID := clusterConfig.GetClusterID()
	podService.CountList = append(podService.CountList, &StatusCount{ClusterName: managedClusterID, Namespace: "default", PodCount: 1})
	t.Cleanup(func() {
		podService.ResetLifecycleData(managedClusterID)
	})
	clusterConfig.resetWatchLifecycle()

	podService.increasePodCountWithUsage(managedClusterID, &pod, usage, clusterConfig.LifecycleGeneration())
	podService.lock.RLock()
	count := 0
	for _, item := range podService.CountList {
		if item.ClusterName == managedClusterID && item.Namespace == "default" {
			count = item.PodCount
		}
	}
	podService.lock.RUnlock()
	if count != 1 {
		t.Fatalf("reset后一次Pod Added应计数一次，实际 %d", count)
	}
}

func TestScanAndMCPRegistrationShareClusterListLock(t *testing.T) {
	clusterService := &clusterService{}
	clusterService.lookupIPFunc = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("172.16.30.10")}, nil
	}
	dbCluster := &ClusterConfig{FileName: "db", ContextName: "mock", Server: "https://db.invalid", Source: ClusterConfigSourceDB, ClusterConnectStatus: constants.ClusterConnectStatusConnected}
	clusterService.clusterConfigs = []*ClusterConfig{dbCluster}
	registrationStarted := make(chan struct{})
	clusterService.registerClusterFunc = func(clusterConfig *ClusterConfig) (bool, error) {
		close(registrationStarted)
		time.Sleep(30 * time.Millisecond)
		clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusConnected
		clusterConfig.Err = ""
		return true, nil
	}
	registerDone := make(chan error, 1)
	go func() {
		_, err := clusterService.RegisterKubeconfigByID("registered", kubeconfigForServer("https://private.cluster.internal:6443"))
		registerDone <- err
	}()
	<-registrationStarted
	scanDone := make(chan struct{})
	go func() {
		clusterService.scanClustersInDB(nil)
		close(scanDone)
	}()

	if err := <-registerDone; err != nil {
		t.Fatalf("并发注册失败: %v", err)
	}
	<-scanDone
	clusters := clusterService.AllClusters()
	if len(clusters) != 1 || clusters[0].Source != ClusterConfigSourceMCP {
		t.Fatalf("扫描不得丢弃并发新增MCP配置: %#v", clusters)
	}
	if clusters[0].ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatalf("并发MCP注册结果不正确: %#v", clusters[0])
	}
	if dbCluster.ClusterConnectStatus != constants.ClusterConnectStatusDisconnected {
		t.Fatalf("并发扫描应断开缺失DB配置: %#v", dbCluster)
	}
}

func TestScanAndRootUnregisterShareClusterListLock(t *testing.T) {
	for attempt := 0; attempt < 20; attempt++ {
		first := &ClusterConfig{FileName: "root", ContextName: "a", Server: "https://a.invalid", Source: ClusterConfigSourceDB, ClusterConnectStatus: constants.ClusterConnectStatusConnected}
		second := &ClusterConfig{FileName: "root", ContextName: "b", Server: "https://b.invalid", Source: ClusterConfigSourceDB, ClusterConnectStatus: constants.ClusterConnectStatusConnected}
		clusterService := &clusterService{clusterConfigs: []*ClusterConfig{first, second}}

		scanDone := make(chan struct{})
		unregisterDone := make(chan bool, 1)
		go func() {
			clusterService.scanClustersInDB(nil)
			close(scanDone)
		}()
		go func() {
			unregisterDone <- clusterService.UnregisterByRootID("root")
		}()
		<-scanDone
		found := <-unregisterDone

		if len(clusterService.clusterConfigs) != 0 {
			t.Fatalf("缺失DB配置被扫描移除后不得残留: attempt=%d configs=%#v", attempt, clusterService.clusterConfigs)
		}
		if first.ClusterConnectStatus != constants.ClusterConnectStatusDisconnected || second.ClusterConnectStatus != constants.ClusterConnectStatusDisconnected {
			t.Fatalf("root注销结果不一致: attempt=%d first=%s second=%s", attempt, first.ClusterConnectStatus, second.ClusterConnectStatus)
		}
		_ = found
	}
}

func TestConnectFailureWaitsBeforeReplacementCommits(t *testing.T) {
	clusterID := fmt.Sprintf("connect-replace-%d", time.Now().UnixNano())
	clusterService := &clusterService{}
	existing := &ClusterConfig{
		FileName:             clusterID,
		ContextName:          "mock",
		Server:               "https://connect.invalid",
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceMCP,
		approvedTarget:       &approvedClusterTarget{Host: "connect.invalid", Port: "443", IP: net.ParseIP("172.16.50.1")},
	}
	clusterService.clusterConfigs = []*ClusterConfig{existing}
	if clusterService.GetClusterByID(existing.GetClusterID()) != existing {
		t.Fatalf("Connect测试前置状态无效: %#v", clusterService.GetClusterByID(existing.GetClusterID()))
	}
	releaseConnect := make(chan struct{})
	var registrationCalls atomic.Int32
	clusterService.registerClusterFunc = func(clusterConfig *ClusterConfig) (bool, error) {
		registrationCalls.Add(1)
		if strings.Contains(clusterConfig.Server, "connect.invalid") {
			<-releaseConnect
			return false, errors.New("connect failed")
		}
		clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusConnected
		clusterConfig.Err = ""
		return true, nil
	}

	replaceLock := clusterService.replacementMutex(existing.GetClusterID())
	replaceLock.Lock()
	connectDone := make(chan struct{})
	go func() {
		clusterService.Connect(existing.GetClusterID())
		close(connectDone)
	}()
	time.Sleep(50 * time.Millisecond)
	if registrationCalls.Load() != 0 {
		t.Fatalf("Connect必须等待同ID替换锁，注册调用次数: %d", registrationCalls.Load())
	}
	replaceLock.Unlock()
	time.Sleep(50 * time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for registrationCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if registrationCalls.Load() != 1 {
		t.Fatalf("解锁后Connect应先执行注册，注册调用次数: %d", registrationCalls.Load())
	}

	replaceDone := make(chan error, 1)
	var replacedConfig *ClusterConfig
	go func() {
		incoming := &ClusterConfig{
			FileName:             clusterID,
			ContextName:          "mock",
			Server:               "https://replacement.invalid",
			kubeConfig:           []byte(kubeconfigForServer("https://replacement.invalid")),
			ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
			Source:               ClusterConfigSourceMCP,
			approvedTarget:       &approvedClusterTarget{Host: "replacement.invalid", Port: "443", IP: net.ParseIP("172.16.50.10")},
		}
		_, err := clusterService.replaceManagedCluster(incoming)
		replacedConfig = incoming
		replaceDone <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if registrationCalls.Load() != 1 {
		t.Fatalf("替换必须在Connect完成前等待，注册调用次数: %d", registrationCalls.Load())
	}
	close(releaseConnect)
	<-connectDone
	if err := <-replaceDone; err != nil {
		t.Fatalf("Connect失败后的替换应成功: %v", err)
	}
	managed := clusterService.GetClusterByID(replacedConfig.GetClusterID())
	if managed == nil || managed.Server != "https://replacement.invalid" || managed.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatalf("最终状态应指向替换成功结果: %#v", managed)
	}
	if registrationCalls.Load() != 2 {
		t.Fatalf("注册调用次数应恰好为两次，实际 %d", registrationCalls.Load())
	}
}

func TestSameIDOverlappingRegistrationsSerializeSafely(t *testing.T) {
	clusterService := &clusterService{}
	clusterService.lookupIPFunc = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("172.16.30.20")}, nil
	}
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	clusterService.registerClusterFunc = func(clusterConfig *ClusterConfig) (bool, error) {
		if strings.Contains(clusterConfig.Server, "first") {
			close(firstStarted)
			<-releaseFirst
			return false, errors.New("first registration failed")
		}
		clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusConnected
		clusterConfig.Err = ""
		return true, nil
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := clusterService.RegisterKubeconfigByID("shared", kubeconfigForServer("https://first.private.cluster.internal:6443"))
		firstDone <- err
	}()
	<-firstStarted
	secondDone := make(chan error, 1)
	go func() {
		_, err := clusterService.RegisterKubeconfigByID("shared", kubeconfigForServer("https://second.private.cluster.internal:6443"))
		secondDone <- err
	}()
	time.Sleep(20 * time.Millisecond)
	close(releaseFirst)

	if firstErr := <-firstDone; firstErr == nil {
		t.Fatal("第一次注册应按测试失败")
	}
	if secondErr := <-secondDone; secondErr != nil {
		t.Fatalf("第二次注册应成功: %v", secondErr)
	}
	managed := clusterService.GetClusterByID("shared/mock")
	if managed == nil || managed.Server != "https://second.private.cluster.internal:6443" || managed.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatalf("同ID替换最终状态应指向第二次成功注册: %#v", managed)
	}
	if len(clusterService.AllClusters()) != 1 {
		t.Fatalf("同ID替换不得产生重复配置: %#v", clusterService.AllClusters())
	}
}

func TestStaleRegistrationFailureKeepsCurrentClient(t *testing.T) {
	target, _ := mockClusterAPI(t, http.StatusOK)
	clusterService := &clusterService{}
	clusterConfig := &ClusterConfig{
		FileName:             "stale",
		ContextName:          "mock",
		Server:               target.URL,
		kubeConfig:           []byte(kubeconfigForServer(target.URL)),
		ClusterConnectStatus: constants.ClusterConnectStatusConnected,
		ServerVersion:        "v1.31.0",
		Source:               ClusterConfigSourceMCP,
		approvedTarget:       approvedTargetFromURL(t, target.URL, net.ParseIP("127.0.0.1")),
	}
	clusterID := clusterConfig.GetClusterID()
	if err := clusterService.LoadRestConfig(clusterConfig); err != nil {
		t.Fatalf("准备当前REST配置失败: %v", err)
	}
	if _, err := kom.Clusters().RegisterByConfigWithID(clusterConfig.GetRestConfig(), clusterID, kom.RegisterDisableCRDWatch()); err != nil {
		t.Fatalf("准备当前kom客户端失败: %v", err)
	}
	t.Cleanup(func() { kom.Clusters().RemoveClusterById(clusterID) })

	clusterService.clusterMu.Lock()
	currentToken := clusterService.registrationSequence.Add(1)
	clusterConfig.registrationToken = currentToken
	clusterService.clusterMu.Unlock()
	if clusterService.markRegistrationFailed(clusterConfig, currentToken-1, errors.New("stale failure")) {
		t.Fatal("过期失败请求应被忽略")
	}
	if kom.Clusters().GetClusterById(clusterID) == nil || clusterConfig.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatalf("过期失败不得移除当前client或改写状态: config=%#v", clusterConfig)
	}
	if !clusterService.markRegistrationFailed(clusterConfig, currentToken, errors.New("current failure")) {
		t.Fatal("当前token失败应执行回滚")
	}
	if kom.Clusters().GetClusterById(clusterID) != nil || clusterConfig.ClusterConnectStatus != constants.ClusterConnectStatusFailed {
		t.Fatalf("当前失败应同步回滚: config=%#v", clusterConfig)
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

func TestConnectKeepsApprovedTargetAndInstallsGuard(t *testing.T) {
	target, requests := mockClusterAPI(t, http.StatusOK)
	clusterService := &clusterService{}
	parsed, err := url.Parse(target.URL)
	if err != nil {
		t.Fatalf("解析测试地址失败: %v", err)
	}
	clusterConfig := &ClusterConfig{
		FileName:             "reconnect",
		ContextName:          "mock",
		Server:               target.URL,
		kubeConfig:           []byte(kubeconfigForServer(target.URL)),
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceMCP,
		approvedTarget: &approvedClusterTarget{
			Host: "private.cluster.internal",
			Port: parsed.Port(),
			IP:   net.ParseIP("172.16.60.10"),
		},
	}
	clusterService.clusterConfigs = []*ClusterConfig{clusterConfig}
	clusterService.registerClusterFunc = func(config *ClusterConfig) (bool, error) {
		if err := clusterService.LoadRestConfig(config); err != nil {
			if !strings.Contains(err.Error(), "超出已批准地址") {
				return false, err
			}
		}
		if config.restConfig == nil || config.restConfig.Dial == nil || config.restConfig.WrapTransport == nil {
			t.Errorf("重连后应保留出站guard: %#v", config.restConfig)
		}
		client, err := rest.HTTPClientFor(config.restConfig)
		if err != nil {
			return false, err
		}
		response, clientErr := client.Get(target.URL + "/version")
		if clientErr == nil {
			_ = response.Body.Close()
		}
		if clientErr == nil || !strings.Contains(clientErr.Error(), "超出已批准地址") {
			return false, fmt.Errorf("未批准目标应被guard拒绝: err=%v", clientErr)
		}
		config.ClusterConnectStatus = constants.ClusterConnectStatusConnected
		config.Err = ""
		return true, nil
	}

	clusterService.Connect(clusterConfig.GetClusterID())
	if *requests != 0 {
		t.Fatalf("guard拒绝后不得访问集群API: %d", *requests)
	}
	if clusterConfig.ClusterConnectStatus != constants.ClusterConnectStatusConnected {
		t.Fatalf("保留approvedTarget的重连应成功: %#v", clusterConfig)
	}
}

func TestConnectRejectsMCPConfigWithoutApprovedTarget(t *testing.T) {
	clusterService := &clusterService{}
	config := &ClusterConfig{
		FileName:             "no-target",
		ContextName:          "mock",
		Server:               "https://private.cluster.internal:6443",
		kubeConfig:           []byte(kubeconfigForServer("https://private.cluster.internal:6443")),
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceMCP,
	}
	clusterService.clusterConfigs = []*ClusterConfig{config}
	clusterService.registerClusterFunc = func(*ClusterConfig) (bool, error) {
		t.Error("缺少approvedTarget时不得注册")
		return true, nil
	}

	clusterService.Connect(config.GetClusterID())
	if config.ClusterConnectStatus != constants.ClusterConnectStatusFailed || config.restConfig != nil {
		t.Fatalf("MCP缺少approvedTarget应拒绝连接: %#v", config)
	}
}

func TestWatcherGenerationIsolatesLateEvents(t *testing.T) {
	podService := PodService()
	nodeService := NodeService()
	config := &ClusterConfig{FileName: "late-events", ContextName: "mock"}
	clusterID := config.GetClusterID()
	oldGeneration := config.LifecycleGeneration()
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "late", Namespace: "default", ResourceVersion: "1"}}
	usage := &kom.ResourceUsageResult{}

	t.Cleanup(func() {
		podService.ResetLifecycleDataGeneration(clusterID, config.LifecycleGeneration())
		nodeService.ResetLifecycleDataGeneration(clusterID, config.LifecycleGeneration())
	})

	config.resetWatchLifecycle()
	staleGeneration := oldGeneration
	currentGeneration := config.LifecycleGeneration()

	podService.increasePodCountWithUsage(clusterID, &pod, usage, staleGeneration)
	podService.UpdatePodLabelsGeneration(clusterID, pod.Namespace, pod.Name, map[string]string{"app": "stale"}, staleGeneration)
	nodeService.UpdateNodeLabelsGeneration(clusterID, "late-node", map[string]string{"zone": "stale"}, staleGeneration)

	if podService.getPodCount(clusterID, pod.Namespace) != 0 || len(podService.GetAllPodLabels(clusterID)) != 0 {
		t.Fatalf("过期Pod事件不得写入: count=%d labels=%#v", podService.getPodCount(clusterID, pod.Namespace), podService.GetAllPodLabels(clusterID))
	}
	if len(nodeService.GetAllNodeLabels(clusterID)) != 0 {
		t.Fatalf("过期Node事件不得恢复标签: %#v", nodeService.GetAllNodeLabels(clusterID))
	}

	podService.increasePodCountWithUsage(clusterID, &pod, usage, currentGeneration)
	podService.UpdatePodLabelsGeneration(clusterID, pod.Namespace, pod.Name, map[string]string{"app": "current"}, currentGeneration)
	nodeService.UpdateNodeLabelsGeneration(clusterID, "current-node", map[string]string{"zone": "current"}, currentGeneration)
	if podService.getPodCount(clusterID, pod.Namespace) != 1 || len(nodeService.GetAllNodeLabels(clusterID)) != 1 {
		t.Fatalf("当前代际事件应写入: count=%d labels=%#v", podService.getPodCount(clusterID, pod.Namespace), nodeService.GetAllNodeLabels(clusterID))
	}
}

func TestIncreasePodCountThroughPublicEntryReleasesLock(t *testing.T) {
	target, _ := mockClusterAPI(t, http.StatusOK)
	clusterService := &clusterService{}
	config := &ClusterConfig{
		FileName:             "pod-entry",
		ContextName:          "mock",
		Server:               target.URL,
		kubeConfig:           []byte(kubeconfigForServer(target.URL)),
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceMCP,
		approvedTarget:       approvedTargetFromURL(t, target.URL, net.ParseIP("127.0.0.1")),
	}
	replaced, err := clusterService.replaceManagedCluster(config)
	if err != nil {
		t.Fatalf("准备真实kom集群失败: %v", err)
	}
	clusterID := replaced.GetClusterID()
	t.Cleanup(func() {
		kom.Clusters().RemoveClusterById(clusterID)
		PodService().ResetLifecycleDataGeneration(clusterID, replaced.LifecycleGeneration())
	})

	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "entry", Namespace: "default", ResourceVersion: "1"}}
	usage := &kom.ResourceUsageResult{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m")}}
	cacheKey := fmt.Sprintf("PodResourceUsage/%s/%s/%s", pod.Namespace, pod.Name, pod.ResourceVersion)
	kom.Cluster(clusterID).ClusterCache().Set(cacheKey, usage, 100)
	kom.Cluster(clusterID).ClusterCache().Wait()
	go PodService().IncreasePodCount(clusterID, &pod)

	lockAcquired := make(chan struct{})
	go func() {
		PodService().lock.Lock()
		close(lockAcquired)
		PodService().lock.Unlock()
	}()
	select {
	case <-lockAcquired:
	case <-time.After(2 * time.Second):
		t.Fatal("IncreasePodCount入口不得永久持有Pod锁")
	}
	time.Sleep(50 * time.Millisecond)
	if PodService().getPodCount(clusterID, pod.Namespace) != 1 {
		t.Fatalf("实际IncreasePodCount入口应完成计数: %d", PodService().getPodCount(clusterID, pod.Namespace))
	}
}

func TestUnregisterWaitsForActiveConnect(t *testing.T) {
	clusterService := &clusterService{}
	config := &ClusterConfig{
		FileName:             "unregister-live",
		ContextName:          "mock",
		Server:               "https://connect.invalid",
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceMCP,
		approvedTarget:       &approvedClusterTarget{Host: "connect.invalid", Port: "443", IP: net.ParseIP("172.16.70.10")},
	}
	clusterService.clusterConfigs = []*ClusterConfig{config}
	registrationStarted := make(chan struct{})
	releaseRegistration := make(chan struct{})
	var registrationCalls atomic.Int32
	clusterService.registerClusterFunc = func(*ClusterConfig) (bool, error) {
		registrationCalls.Add(1)
		close(registrationStarted)
		<-releaseRegistration
		return true, nil
	}

	connectDone := make(chan struct{})
	go func() {
		clusterService.Connect(config.GetClusterID())
		close(connectDone)
	}()
	<-registrationStarted

	unregisterDone := make(chan bool, 1)
	go func() {
		unregisterDone <- clusterService.UnregisterByRootID(config.GetClusterID())
	}()
	select {
	case completed := <-unregisterDone:
		t.Fatalf("注册阻塞期间注销不得提前完成，提前返回: %v", completed)
	case <-time.After(50 * time.Millisecond):
	}
	if registrationCalls.Load() != 1 {
		t.Fatalf("注销应等待进行中的注册，注册调用次数: %d", registrationCalls.Load())
	}
	close(releaseRegistration)
	if !<-unregisterDone {
		t.Fatal("进行中的集群应被注销")
	}
	<-connectDone
	if config.ClusterConnectStatus != constants.ClusterConnectStatusDisconnected || config.registrationToken == 0 {
		t.Fatalf("注销后不得保持连接状态: %#v", config)
	}
}

func TestPodCacheWriteRacesWithLifecycleReset(t *testing.T) {
	target, _ := mockClusterAPI(t, http.StatusOK)
	clusterService := &clusterService{}
	config := &ClusterConfig{
		FileName:             "pod-cache-race",
		ContextName:          "mock",
		Server:               target.URL,
		kubeConfig:           []byte(kubeconfigForServer(target.URL)),
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceMCP,
		approvedTarget:       approvedTargetFromURL(t, target.URL, net.ParseIP("127.0.0.1")),
	}
	managed, err := clusterService.replaceManagedCluster(config)
	if err != nil {
		t.Fatalf("准备Pod缓存race测试集群失败: %v", err)
	}
	clusterID := managed.GetClusterID()
	generation := managed.LifecycleGeneration()
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cache-race", Namespace: "default", ResourceVersion: "1"}}
	cacheKey := PodService().CacheKey(&pod)
	cache := kom.Cluster(clusterID).ClusterCache()
	cache.Set(cacheKey, []*kom.ResourceUsageRow{}, 100)
	cache.Wait()
	t.Cleanup(func() {
		kom.Clusters().RemoveClusterById(clusterID)
		PodService().ResetLifecycleDataGeneration(clusterID, PodService().nextGeneration(clusterID))
	})

	const attempts = 100
	for attempt := 0; attempt < attempts; attempt++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			PodService().CacheAllocatedStatusGeneration(clusterID, &pod, generation)
		}()
		go func() {
			defer wg.Done()
			managed.resetWatchLifecycle()
		}()
		wg.Wait()
		generation = managed.LifecycleGeneration()
	}
}

func TestStaleDirectRegistrationCannotReconnectAfterUnregister(t *testing.T) {
	clusterService := &clusterService{}
	config := &ClusterConfig{FileName: "stale-direct", ContextName: "mock", Source: ClusterConfigSourceMCP}
	clusterService.clusterConfigs = []*ClusterConfig{config}
	clusterService.registerClusterFunc = func(*ClusterConfig) (bool, error) {
		t.Error("过期直接注册不得执行")
		return true, nil
	}

	if !clusterService.unregisterWithReplacementLock(config.GetClusterID()) {
		t.Fatal("集群应能注销")
	}
	barrier := config.registrationToken
	_, err := clusterService.registerClusterNoLock(config, barrier-1)
	if err == nil || config.ClusterConnectStatus == constants.ClusterConnectStatusConnected {
		t.Fatalf("注销后过期注册应被拒绝: err=%v config=%#v", err, config)
	}
}

func TestRegistrationTokenClaimCannotOverwriteDisconnectBarrier(t *testing.T) {
	clusterService := &clusterService{}
	clusterConfig := &ClusterConfig{FileName: "barrier", ContextName: "mock", Source: ClusterConfigSourceMCP}
	staleToken := clusterService.registrationSequence.Add(1)
	barrierToken := clusterService.registrationSequence.Add(1)
	clusterService.clusterMu.Lock()
	clusterConfig.registrationToken = barrierToken
	clusterService.clusterMu.Unlock()

	if clusterService.claimRegistrationTokenNoLock(clusterConfig, staleToken) {
		t.Fatal("过期注册不得覆盖注销barrier")
	}
	if clusterConfig.registrationToken != barrierToken {
		t.Fatalf("注销barrier被过期请求改写: %d", clusterConfig.registrationToken)
	}
}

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
	"testing"
	"time"

	"github.com/weibaohui/k8m/pkg/constants"
	"github.com/weibaohui/k8m/pkg/models"
	"github.com/weibaohui/kom/kom"
	"k8s.io/apimachinery/pkg/watch"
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

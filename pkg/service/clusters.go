package service

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/duke-git/lancet/v2/slice"
	"github.com/robfig/cron/v3"
	"github.com/weibaohui/k8m/internal/dao"
	"github.com/weibaohui/k8m/pkg/comm/utils"
	"github.com/weibaohui/k8m/pkg/constants"
	"github.com/weibaohui/k8m/pkg/flag"
	"github.com/weibaohui/k8m/pkg/models"
	heartbeatinterface "github.com/weibaohui/k8m/pkg/plugins/modules/heartbeat/interface"
	"github.com/weibaohui/k8m/pkg/plugins/modules/k8sgpt/service/analysis"
	"github.com/weibaohui/kom/kom"
	komaws "github.com/weibaohui/kom/kom/aws"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

type clusterService struct {
	clusterConfigs        []*ClusterConfig                    // 文件名+context名称 -> 集群配置
	AggregateDelaySeconds int                                 // 聚合延迟时间
	callbackRegisterFunc  func(cluster *ClusterConfig) func() // 用来注册回调参数的回调方法
	registerClusterFunc   func(cluster *ClusterConfig) (bool, error)
	lookupIPFunc          func(ctx context.Context, host string) ([]net.IP, error)
	clusterMu             sync.Mutex
	replaceLocks          sync.Map
	registrationSequence  atomic.Uint64
}

func newClusterService() *clusterService {
	// Service.ClusterService()使用了init启动，那么会优先于main函数中的执行逻辑（config update from db）
	// 导致return 实例的时候，使用的是cfg中的默认值
	// 因此我们在下面加载下数据库中的配置，确保在后台管理界面中设置的值，是生效的
	_ = ConfigService().UpdateFlagFromDBConfig()
	return &clusterService{
		clusterConfigs:        []*ClusterConfig{},
		AggregateDelaySeconds: 61,
	}
}

func (c *clusterService) SetRegisterCallbackFunc(callback func(cluster *ClusterConfig) func()) {
	c.callbackRegisterFunc = callback
}

type ClusterConfig struct {
	identityMu              sync.Mutex
	ClusterID               string                         `json:"cluster_id,omitempty"`    // 自动生成，不要赋值
	ClusterMD               string                         `json:"cluster_md,omitempty"`    // 自动生成，不要赋值
	FileName                string                         `json:"fileName,omitempty"`      // kubeconfig 文件名称
	ContextName             string                         `json:"contextName,omitempty"`   // context名称
	ClusterName             string                         `json:"clusterName,omitempty"`   // 集群名称
	Server                  string                         `json:"server,omitempty"`        // 集群地址
	ServerVersion           string                         `json:"serverVersion,omitempty"` // 通过这个值来判断集群是否可用
	HeartbeatHistory        []HeartbeatRecord              `json:"heartbeat_history,omitempty"`
	HeartbeatMu             sync.RWMutex                   // 保护HeartbeatHistory的读写锁
	UserName                string                         `json:"userName,omitempty"`                // 用户名
	Namespace               string                         `json:"namespace,omitempty"`               // kubeconfig 限制Namespace
	Err                     string                         `json:"err,omitempty"`                     // 连接错误信息
	NodeStatusAggregated    bool                           `json:"nodeStatusAggregated,omitempty"`    // 是否已聚合节点状态
	PodStatusAggregated     bool                           `json:"podStatusAggregated,omitempty"`     // 是否已聚合容器组状态
	PVCStatusAggregated     bool                           `json:"pvcStatusAggregated,omitempty"`     // 是否已聚合pcv状态
	PVStatusAggregated      bool                           `json:"pvStatusAggregated,omitempty"`      // 是否已聚合pv状态
	IngressStatusAggregated bool                           `json:"ingressStatusAggregated,omitempty"` // 是否已聚合ingress状态
	ClusterConnectStatus    constants.ClusterConnectStatus `json:"clusterConnectStatus,omitempty"`    // 集群连接状态
	IsInCluster             bool                           `json:"isInCluster,omitempty"`             // 是否为集群内运行获取到的配置
	watchStatus             sync.Map                       // watch 类型为key，比如pod,deploy,node,pvc,sc
	restConfig              *rest.Config                   // 直连rest.Config
	kubeConfig              []byte                         // 集群配置.kubeconfig原始文件内容
	approvedTarget          *approvedClusterTarget         // MCP注册后固定用于拨号和请求校验的目标
	registrationToken       uint64                         // 当前替换请求的版本标记
	lifecycleGeneration     uint64                         // watcher事件写入的连接代际
	Source                  ClusterConfigSource            `json:"source,omitempty"`                 // 配置文件来源
	K8sGPTProblemsCount     int                            `json:"k8s_gpt_problems_count,omitempty"` // k8sGPT 扫描结果
	K8sGPTProblemsResult    *analysis.ResultWithStatus     `json:"k8s_gpt_problems,omitempty"`       // k8sGPT 扫描结果
	NotAfter                *time.Time                     `json:"not_after,omitempty"`
	AWSConfig               *komaws.EKSAuthConfig          `json:"aws_config,omitempty"` // AWS EKS配置信息
	IsAWSEKS                bool                           `json:"is_aws_eks,omitempty"` // 标识是否为AWS EKS集群

	// kom 集群注册配置项
	DBID     uint    `json:"id,omitempty"`        // 数据库ID
	ProxyURL string  `json:"proxy_url,omitempty"` // HTTP 代理，例如 http://127.0.0.1:7890
	Timeout  int     `json:"timeout,omitempty"`   // 请求超时时间，单位为秒，默认为 30 秒
	QPS      float32 `json:"qps,omitempty"`       // 每秒查询数限制，默认为 200
	Burst    int     `json:"burst,omitempty"`     // 突发请求数限制，默认为 2000
}
type ClusterConfigSource string

var ClusterConfigSourceFile ClusterConfigSource = "File"
var ClusterConfigSourceDB ClusterConfigSource = "DB"
var ClusterConfigSourceMCP ClusterConfigSource = "MCP"
var ClusterConfigSourceInCluster ClusterConfigSource = "InCluster"
var ClusterConfigSourceAWS ClusterConfigSource = "AWS"

// 记录每个集群的watch 启动情况
// watch 有多种类型，需要记录
type clusterWatchStatus struct {
	WatchType   string          `json:"watchType,omitempty"`
	Started     bool            `json:"started,omitempty"`
	StartedTime time.Time       `json:"startedTime,omitempty"`
	Watcher     watch.Interface `json:"-"`
}

type approvedClusterTarget struct {
	Host string
	Port string
	IP   net.IP
}

type lifecycleGenerationGuard struct {
	mu          sync.Mutex
	generations map[string]uint64
}

func (guard *lifecycleGenerationGuard) set(selectedCluster string, generation uint64) {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.generations == nil {
		guard.generations = make(map[string]uint64)
	}
	guard.generations[selectedCluster] = generation
}

func (guard *lifecycleGenerationGuard) allow(selectedCluster string, generation uint64) bool {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	current, ok := guard.generations[selectedCluster]
	if !ok {
		return generation == 0
	}
	return current == generation
}

type destinationGuardRoundTripper struct {
	base  http.RoundTripper
	guard *approvedClusterTarget
}

// HeartbeatRecord 心跳结果记录条目
// 中文说明：index 为在当前窗口中的位置（1..N），success 表示本次心跳是否成功，time 为发生时间（本地时区）
type HeartbeatRecord struct {
	Index   int    `json:"index"`
	Success bool   `json:"success"`
	Time    string `json:"time"`
}

// SetClusterWatchStarted 设置集群Watch启动状态
func (c *ClusterConfig) SetClusterWatchStarted(watchType string, watcher watch.Interface) {
	c.watchStatus.Store(watchType, &clusterWatchStatus{
		WatchType:   watchType,
		Started:     true,
		StartedTime: time.Now(),
		Watcher:     watcher,
	})
}

// GetClusterWatchStatus 获取集群Watch状态
func (c *ClusterConfig) GetClusterWatchStatus(watchType string) bool {
	if value, ok := c.watchStatus.Load(watchType); ok {
		if watcher, ok := value.(*clusterWatchStatus); ok {
			return watcher.Started
		}
	}
	return false
}

func (c *ClusterConfig) resetWatchLifecycle() {
	c.identityMu.Lock()
	c.lifecycleGeneration++
	lifecycleGeneration := c.lifecycleGeneration
	c.identityMu.Unlock()
	clusterID := c.GetClusterID()
	c.watchStatus.Range(func(key, value interface{}) bool {
		if watchState, ok := value.(*clusterWatchStatus); ok && watchState.Watcher != nil {
			watchState.Watcher.Stop()
			klog.V(6).Infof("%s 停止 Watch  %s", c.ClusterName, watchState.WatchType)
		}
		c.watchStatus.Delete(key)
		return true
	})
	c.NodeStatusAggregated = false
	c.PodStatusAggregated = false
	c.PVCStatusAggregated = false
	c.PVStatusAggregated = false
	c.IngressStatusAggregated = false
	c.approvedTarget = nil
	PodService().ResetLifecycleDataGeneration(clusterID, lifecycleGeneration)
	NodeService().ResetLifecycleDataGeneration(clusterID, lifecycleGeneration)
	PVCService().ResetLifecycleDataGeneration(clusterID, lifecycleGeneration)
	PVService().ResetLifecycleDataGeneration(clusterID, lifecycleGeneration)
	IngressService().ResetLifecycleDataGeneration(clusterID, lifecycleGeneration)
}
func (c *ClusterConfig) GetKubeconfig() string {
	return string(c.kubeConfig)
}

// GetClusterID 根据ClusterConfig，按照 文件名+context名称 获取clusterID
func (c *ClusterConfig) GetClusterID() string {
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	c.setIdentityNoLock()
	return c.ClusterID
}

func (c *ClusterConfig) GetClusterMD() string {
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	c.setIdentityNoLock()
	return c.ClusterMD
}

func (c *ClusterConfig) LifecycleGeneration() uint64 {
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	return c.lifecycleGeneration
}

func (c *ClusterConfig) setIdentityNoLock() {
	id := fmt.Sprintf("%s/%s", c.FileName, c.ContextName)
	if c.IsInCluster {
		id = "InCluster"
	}
	if id == "InCluster/InCluster" {
		id = "InCluster"
	}
	c.ClusterID = id
	c.ClusterMD = utils.MD5Hex(id)
}

func (c *ClusterConfig) GetRestConfig() *rest.Config {
	return c.restConfig
}

// ClusterID 根据ClusterConfig，按照 文件名+context名称 获取clusterID
func (c *clusterService) ClusterID(clusterConfig *ClusterConfig) string {
	return clusterConfig.GetClusterID()
}

// GetClusterByID 获取ClusterConfig
func (c *clusterService) GetClusterByID(id string) *ClusterConfig {
	c.clusterMu.Lock()
	defer c.clusterMu.Unlock()
	return c.getClusterByIDNoLock(id)
}

func (c *clusterService) getClusterByIDNoLock(id string) *ClusterConfig {
	if id == "" {
		return nil
	}
	if id == "InCluster" {
		// InCluster 并没有使用ClusterConfig
		predicate := func(index int, item *ClusterConfig) bool {
			return item.IsInCluster
		}
		if v, ok := slice.FindBy(c.clusterConfigs, predicate); ok {
			return v
		}
	}

	//增加MD5解析，如果ID混用为MD5，也能正常解析
	real_id, err := c.resolveClusterIDNoLock(id)
	if err == nil {
		//报错说明不是md5格式的ID
		//不报错，那就说明是MD5值的id，需要转换回原ID
		id = real_id
	}

	// 解析selectedCluster
	// 第一个/前面的字符是fileName。其他的都是contextName
	// 有可能会出现多个/，如config/aws-x-x-x/demo
	slashIndex := strings.Index(id, "/")
	if slashIndex == -1 {
		return nil
	}
	fileName := id[:slashIndex]
	contextName := id[slashIndex+1:]
	for _, clusterConfig := range c.clusterConfigs {
		if clusterConfig.FileName == fileName && clusterConfig.ContextName == contextName {
			return clusterConfig
		}
	}
	return nil
}

// ResolveClusterID 中文函数注释：将集群标识解析为真实的集群ID。
func (c *clusterService) ResolveClusterID(clusterIdMd5 string) (string, error) {
	c.clusterMu.Lock()
	defer c.clusterMu.Unlock()
	return c.resolveClusterIDNoLock(clusterIdMd5)
}

func (c *clusterService) resolveClusterIDNoLock(clusterIdMd5 string) (string, error) {
	if clusterIdMd5 == "" {
		return "", fmt.Errorf("集群标识不能为空")
	}

	// 1) 优先按 ClusterMD 匹配
	for _, cc := range c.clusterConfigs {
		if cc == nil {
			continue
		}
		if cc.GetClusterID() == "" {
			continue
		}
		if cc.ClusterMD == clusterIdMd5 {
			return cc.ClusterID, nil
		}
	}

	return "", fmt.Errorf("未找到集群: %s", clusterIdMd5)
}

// GetCertificateExpiry 获取集群证书的过期时间
func (c *ClusterConfig) GetCertificateExpiry() time.Time {
	// 检查 kubeConfig 是否为空
	if len(c.kubeConfig) == 0 {
		klog.V(8).Infof("设置NotAfter, 集群[%s] kubeConfig为空", c.ClusterID)
		return time.Time{}
	}

	config, err := clientcmd.Load(c.kubeConfig)
	if err != nil {
		klog.V(8).Infof("设置NotAfter, 解析文件[%s]失败: %v", c.ClusterID, err)
		return time.Time{}
	}

	// 检查 config 是否为空
	if config == nil {
		klog.V(8).Infof("设置NotAfter, 集群[%s] config为空", c.ClusterID)
		return time.Time{}
	}

	// 检查 CurrentContext 是否为空
	if config.CurrentContext == "" {
		klog.V(8).Infof("设置NotAfter, 集群[%s] CurrentContext为空", c.ClusterID)
		return time.Time{}
	}

	// 检查 Contexts 是否为空
	if config.Contexts == nil {
		klog.V(8).Infof("设置NotAfter, 集群[%s] Contexts为空", c.ClusterID)
		return time.Time{}
	}

	// 检查当前 context 是否存在
	currentContext, contextExists := config.Contexts[config.CurrentContext]
	if !contextExists || currentContext == nil {
		klog.V(8).Infof("设置NotAfter, 集群[%s] 当前context[%s]不存在", c.ClusterID, config.CurrentContext)
		return time.Time{}
	}

	// 检查 AuthInfos 是否为空
	if config.AuthInfos == nil {
		klog.V(8).Infof("设置NotAfter, 集群[%s] AuthInfos为空", c.ClusterID)
		return time.Time{}
	}

	// 检查 AuthInfo 名称是否为空
	if currentContext.AuthInfo == "" {
		klog.V(8).Infof("设置NotAfter, 集群[%s] AuthInfo名称为空", c.ClusterID)
		return time.Time{}
	}

	// 获取 authInfo
	authInfo, exists := config.AuthInfos[currentContext.AuthInfo]
	if !exists || authInfo == nil {
		klog.V(8).Infof("设置NotAfter, 集群[%s] authInfo[%s]不存在", c.ClusterID, currentContext.AuthInfo)
		return time.Time{}
	}

	// 检查证书数据是否为空
	if len(authInfo.ClientCertificateData) == 0 {
		klog.V(8).Infof("设置NotAfter, 集群[%s] ClientCertificateData为空", c.ClusterID)
		return time.Time{}
	}

	// 解析证书
	cert, err := utils.ParseCertificate(authInfo.ClientCertificateData)
	if err != nil {
		klog.V(8).Infof("设置NotAfter, 集群[%s]解析证书失败: %v", c.ClusterID, err)
		return time.Time{}
	}

	// 检查证书是否为空
	if cert == nil {
		klog.V(8).Infof("设置NotAfter, 集群[%s]解析出的证书为空", c.ClusterID)
		return time.Time{}
	}

	return cert.NotAfter.Local()
}

// IsConnected 判断集群是否连接
func (c *clusterService) IsConnected(selectedCluster string) bool {
	cluster := c.GetClusterByID(selectedCluster)
	if cluster == nil {
		return false
	}
	if cluster.ClusterConnectStatus == "" {
		return false
	}
	// 加强语义：必须已成功获取过 ServerVersion 才认为“已连接”
	connected := cluster.ClusterConnectStatus == constants.ClusterConnectStatusConnected && cluster.ServerVersion != ""
	return connected
}

func (c *clusterService) DelayStartFunc(f func()) {
	// 延迟启动cron
	// 设置一次性任务的执行时间，例如 5 秒后执行
	schedule := utils.DelayStartSchedule(c.AggregateDelaySeconds)
	cronInstance := cron.New()
	_, err := cronInstance.AddFunc(schedule, f)
	if err != nil {
		klog.Errorf("延迟方法注册失败%v", err)
		return
	}
	cronInstance.Start()
	klog.V(6).Infof("延迟启动cron %ds: %s", c.AggregateDelaySeconds, schedule)
}

// Connect 重新连接集群
// 中文函数注释：尝试连接指定集群。仅在集群不在"已连接"或"连接中"状态时执行实际连接操作。
// 连接过程会先清理旧的连接资源，再尝试重新注册。注意此函数不负责重试逻辑，重试由上层的自动重连循环处理。
func (c *clusterService) Connect(clusterID string) {
	connectLock := c.replacementMutex(clusterID)
	connectLock.Lock()
	defer connectLock.Unlock()

	klog.V(4).Infof("连接集群 %s 开始", clusterID)

	cc := c.GetClusterByID(clusterID)
	if cc == nil {
		klog.V(4).Infof("集群[%s] 不存在，无法连接", clusterID)
		return
	}

	// 只有当集群不是"已连接"或"连接中"状态时，才执行连接操作
	if !(cc.ClusterConnectStatus == constants.ClusterConnectStatusConnected ||
		cc.ClusterConnectStatus == constants.ClusterConnectStatusConnecting) {
		klog.V(4).Infof("集群[%s] 当前状态为[%s]，开始连接操作", clusterID, cc.ClusterConnectStatus)

		approvedTarget := cc.approvedTarget
		// 清理连接资源，但不停止自动重连（第二个参数为 false）
		c.disconnectWithOption(clusterID, false)
		cc.approvedTarget = approvedTarget
		if cc.Source == ClusterConfigSourceMCP && approvedTarget == nil {
			err := fmt.Errorf("MCP集群缺少已批准的连接目标")
			cc.restConfig = nil
			cc.Err = err.Error()
			cc.ClusterConnectStatus = constants.ClusterConnectStatusFailed
			klog.V(4).Infof("集群[%s] 连接失败: %v", clusterID, err)
			return
		}

		// 更新状态为"连接中"
		cc.ClusterConnectStatus = constants.ClusterConnectStatusConnecting
		requestToken := c.registrationSequence.Add(1)
		c.claimRegistrationTokenNoLock(cc, requestToken)

		// 尝试注册集群
		_, err := c.registerManagedCluster(cc, requestToken)
		if err != nil {
			klog.V(4).Infof("集群[%s] 连接失败: %v，等待下一次重试", clusterID, err)
			// 注意：这里不设置状态，让上层重试循环继续工作
			if cc.ClusterConnectStatus == constants.ClusterConnectStatusConnecting {
				cc.ClusterConnectStatus = constants.ClusterConnectStatusFailed
			}
		} else {
			klog.V(4).Infof("集群[%s] 连接成功", clusterID)
		}
	} else {
		klog.V(4).Infof("集群[%s] 当前状态为[%s]，跳过连接操作", clusterID, cc.ClusterConnectStatus)
	}

	klog.V(4).Infof("连接集群 %s 完毕", clusterID)
}

// disconnectWithOption 断开连接（可选是否停止自动重连）
// 中文函数注释：幂等清理指定集群的连接状态与资源；当 stopReconnect 为 true 时，连同自动重连循环一并停止，
// 为 false 时仅做资源清理以便在自动重连循环内使用，避免自我取消导致循环中断。
func (c *clusterService) disconnectWithOption(clusterID string, stopReconnect bool) {
	c.clusterMu.Lock()
	defer c.clusterMu.Unlock()
	c.disconnectWithOptionNoLock(clusterID, stopReconnect)
}

func (c *clusterService) disconnectWithOptionNoLock(clusterID string, stopReconnect bool) {
	klog.V(6).Infof("Disconnect 开始清理集群 %s 原始信息（停止自动重连：%t）", clusterID, stopReconnect)

	cc := c.getClusterByIDNoLock(clusterID)
	if cc == nil {
		return
	}
	// 停止心跳（使用插件）
	if heartbeatManager := heartbeatinterface.GlobalHeartbeatManager; heartbeatManager != nil {
		heartbeatManager.StopHeartbeat(clusterID)
	}
	// 根据需要停止自动重连（使用插件）
	if stopReconnect {
		if heartbeatManager := heartbeatinterface.GlobalHeartbeatManager; heartbeatManager != nil {
			heartbeatManager.StopReconnect(clusterID)
		}
	}
	// 清理本地状态
	cc.ServerVersion = ""
	cc.restConfig = nil
	cc.Err = ""
	cc.ClusterConnectStatus = constants.ClusterConnectStatusDisconnected
	cc.resetWatchLifecycle()
	cc.approvedTarget = nil
	cc.registrationToken = c.registrationSequence.Add(1)
	// 从kom解除
	kom.Clusters().RemoveClusterById(clusterID)
	klog.V(6).Infof("Disconnect 完成清理集群 %s", clusterID)
}

// Disconnect 断开连接
// 中文函数注释：幂等清理指定集群的连接状态与资源，并停止自动重连；用于外部显式断开场景。
func (c *clusterService) Disconnect(clusterID string) {
	c.disconnectWithOption(clusterID, true)
	// 启用主备模式，不再同步集群状态 TODO clean // 集成 Lease（断开后删除租约，仅责任者删除）
	// _ = LeaseManager().EnsureOnDisconnect(context.Background(), clusterID)
}

// Scan 扫描集群
func (c *clusterService) Scan() {
	cfg := flag.Init()
	c.ScanClustersInDir(cfg.KubeConfig)

	c.ScanClustersInDB()
}

// AllClusters 获取所有集群
func (c *clusterService) AllClusters() []*ClusterConfig {
	c.clusterMu.Lock()
	defer c.clusterMu.Unlock()
	clusters := make([]*ClusterConfig, len(c.clusterConfigs))
	copy(clusters, c.clusterConfigs)
	return clusters
}

// ConnectedClusters 获取已连接的集群
func (c *clusterService) ConnectedClusters() []*ClusterConfig {
	connected := slice.Filter(c.AllClusters(), func(index int, item *ClusterConfig) bool {
		return item.ClusterConnectStatus == constants.ClusterConnectStatusConnected
	})
	return connected
}

// FirstClusterID 获取第一个集群ID
func (c *clusterService) FirstClusterID() string {
	clusters := c.ConnectedClusters()
	var selectedCluster string
	if len(clusters) > 0 {
		cluster := clusters[0]
		selectedCluster = c.ClusterID(cluster)
	}
	return selectedCluster
}

// RegisterClustersByPath 根据kubeconfig地址注册集群
func (c *clusterService) RegisterClustersByPath(filePath string) {
	// 如果c.clusterConfigs为空，则返回
	c.clusterMu.Lock()
	empty := len(c.clusterConfigs) == 0
	c.clusterMu.Unlock()
	if empty {
		klog.V(6).Infof("clusterConfigs为空，不进行注册")
		return
	}
	// 处理路径中的 ~ 符号
	expandedPath, err := utils.ExpandHomePath(filePath)
	if err != nil {
		klog.V(6).Infof("展开路径失败: %v", err)
		return
	}
	filePath = expandedPath
	content, err := os.ReadFile(filePath)
	if err != nil {
		klog.V(6).Infof("读取文件[%s]失败: %v", filePath, err)
		return
	}

	config, err := clientcmd.Load(content)
	if err != nil {
		klog.V(6).Infof("解析文件[%s]失败: %v", filePath, err)
	}
	contextName := config.CurrentContext

	fileName := filepath.Base(filePath)
	c.Connect(fmt.Sprintf("%s/%s", fileName, contextName))
}

// ScanClustersInDir 扫描文件夹下的kubeconfig文件，仅扫描形成列表但是不注册集群
func (c *clusterService) ScanClustersInDir(path string) {
	// 处理路径中的 ~ 符号
	expandedPath, err := utils.ExpandHomePath(path)
	if err != nil {
		klog.V(6).Infof("展开路径失败: %v", err)
		return
	}
	path = expandedPath

	// 1. 通过kubeconfig文件，找到所在目录
	dir := filepath.Dir(path)

	// 2. 通过所在目录，找到同目录下的所有文件
	files, err := os.ReadDir(dir)
	if err != nil {
		klog.V(6).Infof("读取文件夹[%s]失败: %v", dir, err)
		return
	}

	// 3. 检查每个文件是否为有效的kubeconfig文件

	for _, file := range files {
		if file.IsDir() {
			continue
		}

		filePath := filepath.Join(dir, file.Name())
		content, err := os.ReadFile(filePath)
		if err != nil {
			klog.V(6).Infof("读取文件[%s]失败: %v", filePath, err)
			continue
		}

		config, err := clientcmd.Load(content)
		if err != nil {
			klog.V(6).Infof("解析文件[%s]失败: %v", filePath, err)
			continue // 解析失败，跳过该文件
		}
		for contextName := range config.Contexts {
			context := config.Contexts[contextName]
			cluster := config.Clusters[context.Cluster]

			clusterConfig := &ClusterConfig{
				FileName:             file.Name(),
				ContextName:          contextName,
				ClusterID:            fmt.Sprintf("%s/%s", file.Name(), contextName),
				UserName:             context.AuthInfo,
				ClusterName:          context.Cluster,
				Namespace:            context.Namespace,
				kubeConfig:           content,
				ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
				Source:               ClusterConfigSourceFile,
			}
			clusterConfig.Server = cluster.Server
			c.AddToClusterList(clusterConfig)
		}
	}

}
func (c *clusterService) ScanClustersInDB() {
	var list []*models.KubeConfig
	err := dao.DB().Model(&models.KubeConfig{}).Find(&list).Error
	if err != nil {
		klog.Errorf("查询集群失败: %v", err)
		return
	}
	c.scanClustersInDB(list)
}

func (c *clusterService) scanClustersInDB(list []*models.KubeConfig) {
	c.clusterMu.Lock()
	defer c.clusterMu.Unlock()
	c.scanClustersInDBNoLock(list)
}

func (c *clusterService) scanClustersInDBNoLock(list []*models.KubeConfig) {
	remaining := make([]*ClusterConfig, 0, len(c.clusterConfigs))
	for _, cc := range c.clusterConfigs {
		if cc.Source == ClusterConfigSourceDB || cc.Source == ClusterConfigSourceAWS {
			// 查一下list中是否存在
			filter := slice.Filter(list, func(index int, item *models.KubeConfig) bool {
				if item.Server == cc.Server && item.User == cc.UserName && item.Cluster == cc.ClusterName {
					return true
				}
				return false
			})
			if len(filter) == 0 {
				// 在数据库中也不存在
				// 从list中删除
				// 删除前先断开连接，避免watcher泄露
				clusterID := cc.GetClusterID()
				c.disconnectWithOptionNoLock(clusterID, true)
				continue
			}
		}
		remaining = append(remaining, cc)
	}
	c.clusterConfigs = remaining

	// 2. 处理数据库中的配置
	for _, item := range list {
		config, err := clientcmd.Load([]byte(item.Content))
		if err != nil {
			klog.V(6).Infof("解析集群 [%s]失败: %v", item.Server, err)
			continue
		}

		// 检查每个context
		for contextName := range config.Contexts {
			context := config.Contexts[contextName]
			cluster := config.Clusters[context.Cluster]

			if context.AuthInfo == item.User {
				// 检查是否已存在该配置
				exists := false
				for _, cc := range c.clusterConfigs {
					if (cc.FileName == string(ClusterConfigSourceAWS)) && cc.Server == cluster.Server && cc.ContextName == contextName {
						exists = true
						break
					}
				}

				// 如果不存在，添加新配置
				if !exists {
					clusterConfig := &ClusterConfig{
						ContextName:          contextName,
						UserName:             context.AuthInfo,
						ClusterName:          context.Cluster,
						Namespace:            context.Namespace,
						kubeConfig:           []byte(item.Content),
						ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
						Server:               cluster.Server,
						Source:               ClusterConfigSourceDB,
						// 从数据库中读取 kom 配置项
						ProxyURL: item.ProxyURL,
						Timeout:  item.Timeout,
						QPS:      item.QPS,
						Burst:    item.Burst,
						DBID:     item.ID,
					}
					if item.DisplayName != "" {
						clusterConfig.FileName = item.DisplayName
					} else {
						clusterConfig.FileName = fmt.Sprintf("%d-%s", item.ID, contextName)
					}

					// aws 单独处理
					if item.IsAWSEKS {
						clusterConfig.Source = ClusterConfigSourceAWS
						eksConfig := &komaws.EKSAuthConfig{
							AccessKey:       item.AccessKey,
							SecretAccessKey: item.SecretAccessKey,
							Region:          item.Region,
							ClusterName:     item.ClusterName,
						}
						clusterConfig.AWSConfig = eksConfig
						clusterConfig.IsAWSEKS = true
						clusterConfig.FileName = string(ClusterConfigSourceAWS)
					}
					clusterConfig.Server = cluster.Server
					if _, err := c.addToClusterListNoLock(clusterConfig); err != nil {
						klog.V(4).Infof("添加数据库集群 [%s] 失败: %v", clusterConfig.GetClusterID(), err)
					}
				}

			}

		}
	}
}

func (c *clusterService) AddToClusterList(clusterConfig *ClusterConfig) (*ClusterConfig, error) {
	c.clusterMu.Lock()
	defer c.clusterMu.Unlock()
	return c.addToClusterListNoLock(clusterConfig)
}

func (c *clusterService) addToClusterListNoLock(clusterConfig *ClusterConfig) (*ClusterConfig, error) {
	// 判断是否已经存在
	if existing := c.getClusterByIDNoLock(clusterConfig.GetClusterID()); existing != nil {
		if existing.Source != clusterConfig.Source {
			return existing, fmt.Errorf("集群标识冲突: %s 已被来源 %s 使用", existing.GetClusterID(), existing.Source)
		}
		existing.ClusterName = clusterConfig.ClusterName
		existing.ContextName = clusterConfig.ContextName
		existing.UserName = clusterConfig.UserName
		existing.Namespace = clusterConfig.Namespace
		existing.Server = clusterConfig.Server
		existing.kubeConfig = clusterConfig.kubeConfig
		existing.Source = clusterConfig.Source
		existing.DBID = clusterConfig.DBID
		existing.ProxyURL = clusterConfig.ProxyURL
		existing.Timeout = clusterConfig.Timeout
		existing.QPS = clusterConfig.QPS
		existing.Burst = clusterConfig.Burst
		existing.approvedTarget = clusterConfig.approvedTarget
		return existing, nil
	}
	c.clusterConfigs = append(c.clusterConfigs, clusterConfig)
	return clusterConfig, nil
}

func (c *clusterService) validateKubeconfigServer(server string) (*approvedClusterTarget, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	parsed, err := url.Parse(server)
	if err != nil {
		return nil, fmt.Errorf("集群地址无效: %w", err)
	}
	if parsed.Scheme != "https" {
		return nil, fmt.Errorf("集群地址必须使用https scheme")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("集群地址不能包含用户凭证、查询参数或fragment")
	}

	host := parsed.Hostname()
	if host == "" || strings.ContainsAny(host, " \t\r\n") {
		return nil, fmt.Errorf("集群地址主机不能为空或包含空白字符")
	}
	if _, err := netip.ParseAddr(host); err == nil && strings.Contains(host, "%") {
		return nil, fmt.Errorf("集群地址不能使用zone标识")
	}

	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNumber == 0 {
		return nil, fmt.Errorf("集群地址端口无效")
	}

	if ip := net.ParseIP(host); ip != nil {
		if !isAllowedClusterIP(ip) {
			return nil, fmt.Errorf("不允许访问集群地址 %s", host)
		}
		return &approvedClusterTarget{Host: strings.ToLower(host), Port: port, IP: net.IP(ip)}, nil
	}

	var resolvedIPs []net.IP
	if c.lookupIPFunc != nil {
		resolvedIPs, err = c.lookupIPFunc(ctx, host)
	} else {
		resolvedAddrs, lookupErr := net.DefaultResolver.LookupIPAddr(ctx, host)
		resolvedIPs = make([]net.IP, 0, len(resolvedAddrs))
		for _, addr := range resolvedAddrs {
			resolvedIPs = append(resolvedIPs, addr.IP)
		}
		err = lookupErr
	}
	if err != nil {
		return nil, fmt.Errorf("解析集群地址 %s 失败: %w", host, err)
	}
	if len(resolvedIPs) == 0 {
		return nil, fmt.Errorf("解析集群地址 %s 没有可用IP", host)
	}
	for _, ip := range resolvedIPs {
		if !isAllowedClusterIP(ip) {
			return nil, fmt.Errorf("集群地址 %s 解析到不允许的IP %s", host, ip)
		}
	}
	return &approvedClusterTarget{Host: strings.ToLower(host), Port: port, IP: net.IP(resolvedIPs[0])}, nil
}

func (target *approvedClusterTarget) validateRequestURL(url *url.URL) error {
	if url == nil || url.Scheme != "https" {
		return fmt.Errorf("集群请求必须使用https")
	}
	if !strings.EqualFold(url.Hostname(), target.Host) || normalizePort(url.Port(), url.Scheme) != target.Port {
		return fmt.Errorf("集群请求目标 %s 超出已批准地址", url.Host)
	}
	return nil
}

func (target *approvedClusterTarget) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" {
		return nil, fmt.Errorf("集群连接仅支持tcp")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("集群连接地址无效: %w", err)
	}
	if !strings.EqualFold(host, target.Host) || normalizePort(port, "https") != target.Port {
		return nil, fmt.Errorf("集群拨号目标 %s 超出已批准地址", address)
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	return dialer.DialContext(ctx, network, net.JoinHostPort(target.IP.String(), port))
}

func normalizePort(port, scheme string) string {
	if port == "" && scheme == "https" {
		return "443"
	}
	return port
}

func applyOutboundGuard(restConfig *rest.Config, target *approvedClusterTarget) {
	if restConfig == nil || target == nil {
		return
	}
	restConfig.Dial = target.dialContext
	innerTransport := restConfig.WrapTransport
	restConfig.WrapTransport = func(base http.RoundTripper) http.RoundTripper {
		if innerTransport != nil {
			base = innerTransport(base)
		}
		return &destinationGuardRoundTripper{base: base, guard: target}
	}
}

func (transport *destinationGuardRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := transport.guard.validateRequestURL(request.URL); err != nil {
		return nil, err
	}
	return transport.base.RoundTrip(request)
}

func isAllowedClusterIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.Equal(net.IPv4bcast) {
		return false
	}

	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("fc00::/7"),
	} {
		if prefix.Contains(addr) {
			return true
		}
	}
	return addr.IsGlobalUnicast()
}

// RegisterKubeconfigByID 通过 kubeconfig 内容注册集群，并保持 ClusterService 与 kom 的状态一致。
// 该方法只应由已通过平台管理员鉴权的入口调用：kubeconfig 中的 server 是受控管理操作的一部分，
// 匿名 MCP 工具不得触发其连接与发现请求。
func (c *clusterService) RegisterKubeconfigByID(clusterID, kubeconfigContent string) (*ClusterConfig, error) {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return nil, fmt.Errorf("集群标识不能为空")
	}
	if strings.ContainsAny(clusterID, "/?#") {
		return nil, fmt.Errorf("集群标识不能包含 /、? 或 #")
	}
	if strings.TrimSpace(kubeconfigContent) == "" {
		return nil, fmt.Errorf("kubeconfig内容不能为空")
	}

	config, err := clientcmd.Load([]byte(kubeconfigContent))
	if err != nil {
		return nil, fmt.Errorf("解析kubeconfig失败: %w", err)
	}
	contextName := config.CurrentContext
	context, ok := config.Contexts[contextName]
	if !ok || context == nil {
		return nil, fmt.Errorf("kubeconfig缺少当前context: %s", contextName)
	}
	cluster, ok := config.Clusters[context.Cluster]
	if !ok || cluster == nil {
		return nil, fmt.Errorf("kubeconfig当前context缺少集群配置: %s", context.Cluster)
	}
	target, err := c.validateKubeconfigServer(cluster.Server)
	if err != nil {
		return nil, err
	}
	if cluster.ProxyURL != "" {
		return nil, fmt.Errorf("MCP注册不支持kubeconfig proxy-url")
	}

	clusterConfig := &ClusterConfig{
		FileName:             clusterID,
		ContextName:          contextName,
		UserName:             context.AuthInfo,
		ClusterName:          context.Cluster,
		Namespace:            context.Namespace,
		kubeConfig:           []byte(kubeconfigContent),
		Server:               cluster.Server,
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceMCP,
		approvedTarget:       target,
	}
	return c.replaceManagedCluster(clusterConfig)
}

func (c *clusterService) replaceManagedCluster(clusterConfig *ClusterConfig) (*ClusterConfig, error) {
	if clusterConfig == nil {
		return nil, fmt.Errorf("集群配置为空")
	}
	replaceLock := c.replacementMutex(clusterConfig.GetClusterID())
	replaceLock.Lock()
	defer replaceLock.Unlock()

	clusterID := clusterConfig.GetClusterID()
	c.clusterMu.Lock()
	existing := c.getClusterByIDNoLock(clusterID)
	conflict := existing != nil && existing.Source != clusterConfig.Source
	c.clusterMu.Unlock()
	if conflict {
		return nil, fmt.Errorf("集群标识冲突: %s 已被来源 %s 使用", clusterID, existing.Source)
	}
	c.disconnectWithOption(clusterID, true)

	managedConfig, err := c.AddToClusterList(clusterConfig)
	if err != nil {
		return nil, fmt.Errorf("注册集群失败: %w", err)
	}
	requestToken := c.registrationSequence.Add(1)
	c.clusterMu.Lock()
	managedConfig.registrationToken = requestToken
	c.clusterMu.Unlock()

	if _, err := c.registerManagedCluster(managedConfig, requestToken); err != nil {
		c.markRegistrationFailed(managedConfig, requestToken, err)
		return managedConfig, err
	}
	return managedConfig, nil
}

func (c *clusterService) replacementMutex(clusterID string) *sync.Mutex {
	value, _ := c.replaceLocks.LoadOrStore(clusterID, &sync.Mutex{})
	return value.(*sync.Mutex)
}

func (c *clusterService) markRegistrationFailed(managedConfig *ClusterConfig, requestToken uint64, registrationErr error) bool {
	c.clusterMu.Lock()
	stale := managedConfig.registrationToken != requestToken
	if !stale {
		managedConfig.restConfig = nil
		managedConfig.ServerVersion = ""
		managedConfig.ClusterConnectStatus = constants.ClusterConnectStatusFailed
		managedConfig.Err = registrationErr.Error()
	}
	c.clusterMu.Unlock()
	if stale {
		klog.V(4).Infof("集群 %s 过期注册失败被忽略，保留当前注册结果", managedConfig.GetClusterID())
		return false
	}
	kom.Clusters().RemoveClusterById(managedConfig.GetClusterID())
	return true
}

func (c *clusterService) claimRegistrationTokenNoLock(clusterConfig *ClusterConfig, requestToken uint64) bool {
	c.clusterMu.Lock()
	defer c.clusterMu.Unlock()
	if clusterConfig.registrationToken > requestToken {
		return false
	}
	clusterConfig.registrationToken = requestToken
	return true
}

func (c *clusterService) registerManagedCluster(clusterConfig *ClusterConfig, requestToken uint64) (bool, error) {
	c.clusterMu.Lock()
	stale := clusterConfig.registrationToken != requestToken
	c.clusterMu.Unlock()
	if stale {
		return false, fmt.Errorf("注册代际已过期")
	}
	if c.registerClusterFunc != nil {
		return c.registerClusterFunc(clusterConfig)
	}
	return c.registerClusterNoLock(clusterConfig, requestToken)
}

// UnregisterByRootID 注销由 RegisterKubeconfigByID 引入的集群，同步清理连接状态和自动重连。
func (c *clusterService) UnregisterByRootID(clusterID string) bool {
	c.clusterMu.Lock()
	clusterConfig := c.getClusterByIDNoLock(clusterID)
	if clusterConfig != nil {
		exactID := clusterConfig.GetClusterID()
		c.clusterMu.Unlock()
		return c.unregisterWithReplacementLock(exactID)
	}
	found := false
	configs := make([]*ClusterConfig, len(c.clusterConfigs))
	copy(configs, c.clusterConfigs)
	c.clusterMu.Unlock()
	for _, clusterConfig := range configs {
		if clusterConfig == nil || clusterConfig.FileName != clusterID {
			continue
		}
		if c.unregisterWithReplacementLock(clusterConfig.GetClusterID()) {
			found = true
		}
	}
	return found
}

func (c *clusterService) unregisterWithReplacementLock(clusterID string) bool {
	replaceLock := c.replacementMutex(clusterID)
	replaceLock.Lock()
	defer replaceLock.Unlock()

	c.clusterMu.Lock()
	clusterConfig := c.getClusterByIDNoLock(clusterID)
	if clusterConfig == nil {
		c.clusterMu.Unlock()
		return false
	}
	clusterConfig.registrationToken = c.registrationSequence.Add(1)
	c.clusterMu.Unlock()
	c.disconnectWithOption(clusterID, true)
	return true
}

// Deprecated
// RegisterClustersInDir 注册集群,扫描文件夹下的kubeconfig文件，注册集群
func (c *clusterService) RegisterClustersInDir(path string) {
	// 1. 通过kubeconfig文件，找到所在目录
	dir := filepath.Dir(path)

	// 2. 通过所在目录，找到同目录下的所有文件
	files, err := os.ReadDir(dir)
	if err != nil {
		klog.V(6).Infof("读取文件夹[%s]失败: %v", dir, err)
		return
	}

	// 3. 检查每个文件是否为有效的kubeconfig文件

	for _, file := range files {
		if file.IsDir() {
			continue
		}

		filePath := filepath.Join(dir, file.Name())
		content, err := os.ReadFile(filePath)
		if err != nil {
			klog.V(6).Infof("读取文件[%s]失败: %v", filePath, err)
			continue
		}

		config, err := clientcmd.Load(content)
		if err != nil {
			klog.V(6).Infof("解析文件[%s]失败: %v", filePath, err)
			continue // 解析失败，跳过该文件
		}
		for contextName := range config.Contexts {
			context := config.Contexts[contextName]
			cluster := config.Clusters[context.Cluster]

			clusterConfig := &ClusterConfig{
				FileName:             file.Name(),
				ContextName:          contextName,
				UserName:             context.AuthInfo,
				ClusterName:          context.Cluster,
				Namespace:            context.Namespace,
				kubeConfig:           content,
				ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
				Source:               ClusterConfigSourceFile,
			}
			clusterConfig.Server = cluster.Server
			c.AddToClusterList(clusterConfig)
		}
	}

	// 注册
	c.clusterMu.Lock()
	registerConfigs := make([]*ClusterConfig, len(c.clusterConfigs))
	copy(registerConfigs, c.clusterConfigs)
	c.clusterMu.Unlock()
	for _, clusterConfig := range registerConfigs {
		// 改为只注册CurrentContext的这个
		_, _ = c.RegisterCluster(clusterConfig)
	}
	// 打印serverVersion
	c.clusterMu.Lock()
	logConfigs := make([]*ClusterConfig, len(c.clusterConfigs))
	copy(logConfigs, c.clusterConfigs)
	c.clusterMu.Unlock()
	for _, clusterConfig := range logConfigs {
		klog.V(6).Infof("ServerVersion: %s/%s: %s[%s] using user: %s", clusterConfig.FileName, clusterConfig.ContextName, clusterConfig.ServerVersion, clusterConfig.Server, clusterConfig.UserName)
	}
}

// RegisterCluster 从已扫描的集群列表中注册指定的某个集群
// 负责单次注册尝试，不处理重试逻辑。连接失败时返回错误，
// 由调用方（Connect 方法）负责设置状态为 Failed 以配合上层的重试机制。
// 致命错误（如配置错误）会直接在本方法中设置为失败状态。
func (c *clusterService) RegisterCluster(clusterConfig *ClusterConfig) (bool, error) {
	if clusterConfig == nil {
		return false, fmt.Errorf("集群配置为空")
	}
	requestToken := c.registrationSequence.Add(1)
	replaceLock := c.replacementMutex(clusterConfig.GetClusterID())
	replaceLock.Lock()
	defer replaceLock.Unlock()
	if !c.claimRegistrationTokenNoLock(clusterConfig, requestToken) {
		return false, fmt.Errorf("注册代际已过期")
	}
	return c.registerClusterNoLock(clusterConfig, requestToken)
}

func (c *clusterService) registerClusterNoLock(clusterConfig *ClusterConfig, requestToken uint64) (bool, error) {
	clusterID := clusterConfig.GetClusterID()
	c.clusterMu.Lock()
	stale := clusterConfig.registrationToken != requestToken
	c.clusterMu.Unlock()
	if stale {
		err := fmt.Errorf("注册代际已过期")
		klog.V(4).Infof("集群[%s] 忽略过期注册: %v", clusterID, err)
		return false, err
	}
	klog.V(6).Infof("开始注册集群 %s [来源：%s]", clusterID, clusterConfig.Source)

	// AWS EKS 集群处理
	if clusterConfig.IsAWSEKS {
		if clusterConfig.AWSConfig == nil {
			err := fmt.Errorf("AWS EKS 集群[%s]缺少 AWSConfig", clusterID)
			clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusFailed // 配置错误属于致命错误
			clusterConfig.Err = err.Error()
			return false, err
		}

		// 构建注册选项
		opts := c.buildRegisterOptions(clusterConfig)
		// 使用带 ID 的注册确保幂等
		if _, err := kom.Clusters().RegisterAWSClusterWithID(clusterConfig.AWSConfig, clusterID, opts...); err != nil {
			klog.V(4).Infof("注册 AWS 集群[%s]失败: %v", clusterID, err)
			clusterConfig.Err = err.Error()
			return false, err // 保持"连接中"状态
		}

		// 注册成功后校验连通性
		if err := c.LoadRestConfig(clusterConfig); err != nil {
			clusterConfig.Err = err.Error()
			return false, err // 保持"连接中"状态
		}
	} else {
		// 非 AWS 集群处理
		if err := c.LoadRestConfig(clusterConfig); err != nil {
			clusterConfig.Err = err.Error()
			return false, err // 保持"连接中"状态
		}

		if clusterConfig.IsInCluster {
			// InCluster 模式
			if _, err := kom.Clusters().RegisterInCluster(); err != nil {
				klog.V(4).Infof("注册集群[%s]失败: %v", clusterID, err)
				clusterConfig.Err = err.Error()
				return false, err // 保持"连接中"状态
			}
		} else {
			// 集群外模式
			opts := c.buildRegisterOptions(clusterConfig)
			if _, err := kom.Clusters().RegisterByConfigWithID(clusterConfig.GetRestConfig(), clusterID, opts...); err != nil {
				klog.V(4).Infof("注册集群[%s]失败: %v", clusterID, err)
				clusterConfig.Err = err.Error()
				return false, err // 保持"连接中"状态
			}
		}
	}

	// 所有注册步骤成功完成，更新状态
	klog.V(4).Infof("成功注册集群: %s [%s]", clusterID, clusterConfig.Server)
	clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusConnected
	clusterConfig.Err = "" // 清除错误信息

	// 启动心跳（使用插件）
	if heartbeatManager := heartbeatinterface.GlobalHeartbeatManager; heartbeatManager != nil {
		heartbeatManager.StartHeartbeat(clusterID)
	} else {
		klog.V(6).Infof("心跳插件未启用，跳过心跳启动")
	}

	// 执行回调注册
	if c.callbackRegisterFunc != nil {
		c.callbackRegisterFunc(clusterConfig)
	}

	// 启用主备模式，不再同步集群状态 TODO clean
	// 集成 Lease（连接成功后创建租约并占有）
	// _ = LeaseManager().EnsureOnConnect(context.Background(), clusterID)

	return true, nil
}

// LoadRestConfig 校验集群是否可连接，并更新状态
func (c *clusterService) LoadRestConfig(config *ClusterConfig) error {
	var restConfig *rest.Config
	var err error
	if config.IsInCluster {
		// 集群内模式（严格处理错误，避免误判为连通）
		restConfig, err = rest.InClusterConfig()
		if err != nil {
			klog.V(6).Infof("加载 InCluster 配置失败 %s: %v", config.GetClusterID(), err)
			config.Err = err.Error()
			config.ClusterConnectStatus = constants.ClusterConnectStatusFailed
			return err
		}
	} else {
		// 集群外模式
		lines := strings.Split(string(config.kubeConfig), "\n")
		for i, line := range lines {
			if strings.HasPrefix(line, "current-context:") {
				lines[i] = "current-context: " + config.ContextName
			}
		}
		bytes := []byte(strings.Join(lines, "\n"))
		restConfig, err = clientcmd.RESTConfigFromKubeConfig(bytes)
		if err != nil {
			klog.V(4).Infof("解析集群REST配置失败 %s: %v", config.GetClusterID(), err)
			config.restConfig = nil
			config.Err = err.Error()
			config.ClusterConnectStatus = constants.ClusterConnectStatusFailed
			return err
		}

	}
	config.restConfig = restConfig

	if config.Source == ClusterConfigSourceMCP {
		if config.approvedTarget == nil {
			config.restConfig = nil
			err := fmt.Errorf("MCP集群缺少已批准的连接目标")
			config.Err = err.Error()
			config.ClusterConnectStatus = constants.ClusterConnectStatusFailed
			return err
		}
		if restConfig.Proxy != nil {
			config.restConfig = nil
			err := fmt.Errorf("MCP注册不支持kubeconfig proxy-url")
			config.Err = err.Error()
			config.ClusterConnectStatus = constants.ClusterConnectStatusFailed
			return err
		}
		applyOutboundGuard(config.restConfig, config.approvedTarget)
	}

	if config.IsAWSEKS {
		theaws := kom.Clusters().GetClusterById(config.ClusterID)
		if theaws != nil && theaws.AWSAuthProvider != nil {
			if token, _, errT := theaws.AWSAuthProvider.GetToken(context.Background()); errT == nil {
				config.restConfig.BearerToken = token
				klog.V(6).Infof("成功为 AWS EKS 集群[%s]设置 Bearer Token", config.ClusterID)
			} else {
				klog.V(4).Infof("获取 AWS EKS 集群[%s] Token 失败: %v", config.ClusterID, errT)
			}
		} else {
			klog.V(4).Infof("无法为 AWS EKS 集群[%s]获取 Token：集群或 AWSAuthProvider 不可用", config.ClusterID)
		}
	}

	// 校验集群是否可连接
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		klog.V(6).Infof("创建clientset失败 %s: %v", config.GetClusterID(), err)
		config.Err = err.Error()
		config.ClusterConnectStatus = constants.ClusterConnectStatusFailed
		return err
	}

	// 尝试获取集群版本以验证连接
	info, err := clientset.ServerVersion()
	if err != nil {
		klog.V(6).Infof("连接集群失败 %s: %v", config.GetClusterID(), err)
		config.Err = err.Error()
		config.ClusterConnectStatus = constants.ClusterConnectStatusFailed
		return err
	}
	klog.V(6).Infof("LoadRestConfig 获取集群 版本成功 %s", config.GetClusterID())
	config.ServerVersion = info.GitVersion
	return err
}

// RegisterInCluster 将InCluster的配置注册到集群列表中
func (c *clusterService) RegisterInCluster() {

	// 获取InCluster的配置
	config, err := rest.InClusterConfig()
	if err != nil {
		cfg := flag.Init()
		cfg.InCluster = false
		klog.Errorf("获取InCluster的配置失败,InCluster模式关闭.错误：%v", err)
		return
	}

	// 3. 生成 ClusterConfig
	clusterConfig := &ClusterConfig{
		ClusterName:          "kubernetes", // InCluster 模式没有 context, 设定默认名称
		FileName:             "InCluster",
		ContextName:          "InCluster",
		ClusterID:            "InCluster",
		Server:               config.Host,
		IsInCluster:          true,
		restConfig:           config,
		ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
		Source:               ClusterConfigSourceInCluster,
	}

	c.AddToClusterList(clusterConfig)
	_, _ = c.RegisterCluster(clusterConfig)
}

func (c *ClusterConfig) SetClusterScanStatus(result *analysis.ResultWithStatus) {
	c.K8sGPTProblemsCount = result.Problems
	c.K8sGPTProblemsResult = result

}
func (c *ClusterConfig) GetClusterScanResult() *analysis.ResultWithStatus {

	return c.K8sGPTProblemsResult

}

// =========================== 集群服务增强方法 ===========================

// validateAWSConfig 验证AWS配置
func (c *clusterService) validateAWSConfig(config *komaws.EKSAuthConfig) error {
	if config == nil {
		return fmt.Errorf("AWS配置不能为空")
	}

	if config.AccessKey == "" {
		return fmt.Errorf("AWS Access Key不能为空")
	}

	if config.SecretAccessKey == "" {
		return fmt.Errorf("AWS Secret Access Key不能为空")
	}

	if config.Region == "" {
		return fmt.Errorf("AWS区域不能为空")
	}

	if config.ClusterName == "" {
		return fmt.Errorf("EKS集群名称不能为空")
	}

	return nil
}

// RegisterAWSEKSCluster 注册AWS EKS集群
func (c *clusterService) RegisterAWSEKSCluster(config *komaws.EKSAuthConfig) (*ClusterConfig, error) {
	// 参数验证
	if err := c.validateAWSConfig(config); err != nil {
		return nil, fmt.Errorf("AWS配置验证失败: %w", err)
	}

	// 将项目内部的AWSEKSConfig转换为kom库要求的kom.aws.EKSAuthConfig
	eksAuthConfig := &komaws.EKSAuthConfig{
		AccessKey:       config.AccessKey,
		SecretAccessKey: config.SecretAccessKey,
		Region:          config.Region,
		ClusterName:     config.ClusterName,
	}

	kg := komaws.NewKubeconfigGenerator()
	content, err := kg.GenerateFromAWS(eksAuthConfig)
	if err != nil {
		return nil, fmt.Errorf("生成AWS EKS集群配置文件失败: %w", err)
	}
	kubeconfig, err := clientcmd.Load([]byte(content))
	if err != nil {
		klog.V(6).Infof("解析 AWS EKS集群kubeconfig配置失败: %v", err)
		return nil, fmt.Errorf("生成AWS EKS集群配置文件失败: %w", err)
	}

	// 只取第一个context
	var contextName string
	var clusterConfig *ClusterConfig
	for name := range kubeconfig.Contexts {
		contextName = name
		break
	}
	if contextName != "" {
		context := kubeconfig.Contexts[contextName]
		cluster := kubeconfig.Clusters[context.Cluster]

		clusterConfig = &ClusterConfig{
			FileName:             string(ClusterConfigSourceAWS),
			ContextName:          contextName,
			ClusterName:          context.Cluster,
			Namespace:            context.Namespace,
			Server:               cluster.Server,
			kubeConfig:           []byte(content),
			ClusterConnectStatus: constants.ClusterConnectStatusDisconnected,
			Source:               ClusterConfigSourceAWS,
			IsAWSEKS:             true,
			AWSConfig:            config,
		}
		clusterID := clusterConfig.GetClusterID()

		// 构建注册选项（使用默认值，因为此方法没有传入 kom 配置项）
		opts := c.buildRegisterOptions(clusterConfig)
		// 使用kom统一的AWS EKS集群注册方法
		_, err = kom.Clusters().RegisterAWSClusterWithID(eksAuthConfig, clusterID, opts...)
		if err != nil {
			clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusFailed
			clusterConfig.Err = err.Error()
			return nil, fmt.Errorf("注册AWS EKS集群失败: %w", err)
		}

		// 添加到集群列表
		c.AddToClusterList(clusterConfig)

		// 校验连通性并设置ServerVersion
		if err := c.LoadRestConfig(clusterConfig); err != nil {
			clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusFailed
			clusterConfig.Err = err.Error()
			return nil, fmt.Errorf("AWS EKS集群连通性校验失败: %w", err)
		}

		clusterConfig.ClusterConnectStatus = constants.ClusterConnectStatusConnected
		clusterConfig.Err = ""
		klog.V(4).Infof("成功注册AWS EKS集群: %s [%s]", config.ClusterName, clusterID)
	}

	return clusterConfig, nil
}

// buildRegisterOptions 根据 ClusterConfig 构建 kom 注册选项
func (c *clusterService) buildRegisterOptions(clusterConfig *ClusterConfig) []kom.RegisterOption {
	klog.V(6).Infof("开始构建集群 %s 的注册选项配置", clusterConfig.ClusterID)
	var opts []kom.RegisterOption

	// 设置代理
	if clusterConfig.ProxyURL != "" {
		klog.V(6).Infof("设置集群 %s 代理URL: %s", clusterConfig.ClusterID, clusterConfig.ProxyURL)
		opts = append(opts, kom.RegisterProxyURL(clusterConfig.ProxyURL))
	} else {
		klog.V(6).Infof("集群 %s 未设置代理URL", clusterConfig.ClusterID)
	}

	// 设置超时时间
	if clusterConfig.Timeout > 0 {
		klog.V(6).Infof("设置集群 %s 超时时间: %d 秒", clusterConfig.ClusterID, clusterConfig.Timeout)
		opts = append(opts, kom.RegisterTimeout(time.Duration(clusterConfig.Timeout)*time.Second))
	} else {
		klog.V(6).Infof("集群 %s 使用默认超时时间", clusterConfig.ClusterID)
	}

	// 设置 QPS
	if clusterConfig.QPS > 0 {
		klog.V(6).Infof("设置集群 %s QPS 限制: %.2f", clusterConfig.ClusterID, clusterConfig.QPS)
		opts = append(opts, kom.RegisterQPS(clusterConfig.QPS))
	} else {
		klog.V(6).Infof("集群 %s 使用默认 QPS 限制", clusterConfig.ClusterID)
	}

	// 设置 Burst
	if clusterConfig.Burst > 0 {
		klog.V(6).Infof("设置集群 %s Burst 限制: %d", clusterConfig.ClusterID, clusterConfig.Burst)
		opts = append(opts, kom.RegisterBurst(clusterConfig.Burst))
	} else {
		klog.V(6).Infof("集群 %s 使用默认 Burst 限制", clusterConfig.ClusterID)
	}

	klog.V(6).Infof("集群 %s 注册选项配置完成，共配置 %d 个选项", clusterConfig.ClusterID, len(opts))
	return opts
}

// UpdateClusterConfig 更新已加载集群的配置参数
// @Description 根据数据库ID更新已加载集群的ProxyURL、Timeout、QPS、Burst配置，并重新注册已连接的集群
// @Param dbID 数据库中的集群配置ID
// @Param proxyURL HTTP代理URL
// @Param timeout 请求超时时间（秒）
// @Param qps 每秒查询数限制
// @Param burst 突发请求数限制
func (c *clusterService) UpdateClusterConfig(dbID uint, proxyURL string, timeout int, qps float32, burst int) error {
	klog.V(6).Infof("开始更新集群配置，数据库ID: %d", dbID)

	// 查找对应的集群配置
	var targetCluster *ClusterConfig
	c.clusterMu.Lock()
	for _, cluster := range c.clusterConfigs {
		if cluster.DBID == dbID {
			targetCluster = cluster
			break
		}
	}
	c.clusterMu.Unlock()

	if targetCluster == nil {
		klog.V(4).Infof("未找到数据库ID为 %d 的集群配置", dbID)
		return fmt.Errorf("未找到数据库ID为 %d 的集群配置", dbID)
	}

	klog.V(6).Infof("找到集群配置: %s [%s]", targetCluster.ClusterID, targetCluster.Server)

	// 记录原始配置用于日志
	oldProxyURL := targetCluster.ProxyURL
	oldTimeout := targetCluster.Timeout
	oldQPS := targetCluster.QPS
	oldBurst := targetCluster.Burst

	// 更新配置参数
	targetCluster.ProxyURL = proxyURL
	targetCluster.Timeout = timeout
	targetCluster.QPS = qps
	targetCluster.Burst = burst

	klog.V(6).Infof("集群 %s 配置更新: ProxyURL [%s->%s], Timeout [%d->%d], QPS [%.2f->%.2f], Burst [%d->%d]",
		targetCluster.ClusterID, oldProxyURL, proxyURL, oldTimeout, timeout, oldQPS, qps, oldBurst, burst)

	// 如果集群已连接，需要重新注册以应用新配置
	if targetCluster.ClusterConnectStatus == constants.ClusterConnectStatusConnected {
		klog.V(6).Infof("集群 %s 已连接，开始重新注册以应用新配置", targetCluster.ClusterID)

		// 重新连接，这会使用新的配置参数
		go func() {
			time.Sleep(200 * time.Millisecond) // 稍微延迟一下再重连
			c.Connect(targetCluster.ClusterID)
		}()

		klog.V(4).Infof("集群 %s 配置更新完成，已启动重新连接", targetCluster.ClusterID)
	} else {
		klog.V(6).Infof("集群 %s 未连接，配置更新完成，下次连接时将使用新配置", targetCluster.ClusterID)
	}

	return nil
}

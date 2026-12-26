package service

import (
	"sync"

	"github.com/duke-git/lancet/v2/slice"
	"github.com/robfig/cron/v3"
	utils2 "github.com/weibaohui/k8m/pkg/comm/utils"
	"github.com/weibaohui/kom/kom"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/klog/v2"
)

type ingressService struct {
	CountList []*ingressCount
	lifecycle lifecycleGenerationGuard
	lock      sync.RWMutex
}

// 定义结构体，为按ingressClassName统计数量，包括集群、name、数量
type ingressCount struct {
	ClusterName string // 集群名称
	Name        string // ingressClassName
	Count       int    // 数量
}

func (p *ingressService) ResetLifecycleData(selectedCluster string) {
	p.ResetLifecycleDataGeneration(selectedCluster, 0)
}

func (p *ingressService) ResetLifecycleDataGeneration(selectedCluster string, generation uint64) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.lifecycle.set(selectedCluster, generation)
	p.CountList = slice.Filter(p.CountList, func(index int, item *ingressCount) bool {
		return item.ClusterName != selectedCluster
	})
}

// IncreaseIngressCount 增加ingress统计数据
func (p *ingressService) IncreaseIngressCount(selectedCluster string, ingress *networkingv1.Ingress) {
	p.increaseIngressCountGeneration(selectedCluster, ingress, 0)
}

func (p *ingressService) IncreaseIngressCountGeneration(selectedCluster string, ingress *networkingv1.Ingress, generation uint64) {
	p.increaseIngressCountGeneration(selectedCluster, ingress, generation)
}

func (p *ingressService) increaseIngressCountGeneration(selectedCluster string, ingress *networkingv1.Ingress, generation uint64) {
	p.lock.Lock()
	defer p.lock.Unlock()
	if !p.lifecycle.allow(selectedCluster, generation) {
		return
	}

	// 检查 ingress.Spec.IngressClassName 是否为 nil，避免空指针异常
	if ingress.Spec.IngressClassName == nil {
		return
	}

	h := slice.Filter(p.CountList, func(index int, item *ingressCount) bool {
		return item.ClusterName == selectedCluster && item.Name == *ingress.Spec.IngressClassName
	})
	if len(h) == 0 {
		p.CountList = append(p.CountList, &ingressCount{
			ClusterName: selectedCluster,
			Name:        *ingress.Spec.IngressClassName,
			Count:       1,
		})
		return
	}
	if len(h) == 1 {
		h[0].Count = h[0].Count + 1
		return
	}
}

// ReduceIngressCount 减少ingress统计数据
func (p *ingressService) ReduceIngressCount(selectedCluster string, ingress *networkingv1.Ingress) {
	p.reduceIngressCountGeneration(selectedCluster, ingress, 0)
}

func (p *ingressService) ReduceIngressCountGeneration(selectedCluster string, ingress *networkingv1.Ingress, generation uint64) {
	p.reduceIngressCountGeneration(selectedCluster, ingress, generation)
}

func (p *ingressService) reduceIngressCountGeneration(selectedCluster string, ingress *networkingv1.Ingress, generation uint64) {
	p.lock.Lock()
	defer p.lock.Unlock()
	if !p.lifecycle.allow(selectedCluster, generation) {
		return
	}

	// 检查 ingress.Spec.IngressClassName 是否为 nil，避免空指针异常
	if ingress.Spec.IngressClassName == nil {
		return
	}
	h := slice.Filter(p.CountList, func(index int, item *ingressCount) bool {
		return item.ClusterName == selectedCluster && item.Name == *ingress.Spec.IngressClassName
	})
	if len(h) == 0 {
		return
	}
	if len(h) == 1 {
		h[0].Count = h[0].Count - 1
		if h[0].Count < 0 {
			h[0].Count = 0
		}
	}
}

// GetIngressCount 按IngressClassName获取ingress统计数据
func (p *ingressService) GetIngressCount(selectedCluster string, name string) int {
	p.lock.RLock()
	defer p.lock.RUnlock()
	for _, item := range p.CountList {
		if item.ClusterName == selectedCluster && item.Name == name {
			return item.Count
		}
	}
	return 0
}

func (p *ingressService) Watch() {
	inst := cron.New()
	_, err := inst.AddFunc("@every 1m", func() {
		clusters := ClusterService().ConnectedClusters()
		for _, cluster := range clusters {
			if !cluster.GetClusterWatchStatus("ingress") {
				watcher := p.watchSingleCluster(cluster)
				cluster.SetClusterWatchStarted("ingress", watcher)
			}
		}
	})
	if err != nil {
		klog.Errorf("新增Ingress状态定时更新任务报错: %v\n", err)
	}
	inst.Start()
	klog.V(6).Infof("新增Ingress状态定时更新任务【@every 1m】\n")
}

func (p *ingressService) watchSingleCluster(cluster *ClusterConfig) watch.Interface {
	selectedCluster := ClusterService().ClusterID(cluster)
	generation := cluster.LifecycleGeneration()
	var watcher watch.Interface
	var ingress networkingv1.Ingress
	ctx := utils2.GetContextWithAdmin()
	err := kom.Cluster(selectedCluster).WithContext(ctx).Resource(&ingress).AllNamespace().Watch(&watcher).Error
	if err != nil {
		klog.Errorf("%s 创建ingress监听器失败 %v", selectedCluster, err)
		return nil
	}
	go func() {
		klog.V(6).Infof("%s start watch ingress", selectedCluster)
		defer watcher.Stop()
		for event := range watcher.ResultChan() {
			err = kom.Cluster(selectedCluster).WithContext(ctx).Tools().ConvertRuntimeObjectToTypedObject(event.Object, &ingress)
			if err != nil {
				klog.V(6).Infof("%s 无法将对象转换为 *v1.Ingress 类型: %v", selectedCluster, err)
				return
			}
			switch event.Type {
			case watch.Added:
				p.IncreaseIngressCountGeneration(selectedCluster, &ingress, generation)
				klog.V(6).Infof("%s 添加Ingress [ %s/%s ]\n", selectedCluster, ingress.Namespace, ingress.Name)
			case watch.Modified:
				klog.V(6).Infof("%s 修改Ingress [ %s/%s ]\n", selectedCluster, ingress.Namespace, ingress.Name)
			case watch.Deleted:
				p.ReduceIngressCountGeneration(selectedCluster, &ingress, generation)
				klog.V(6).Infof("%s 删除Ingress [ %s/%s ]\n", selectedCluster, ingress.Namespace, ingress.Name)
			}
		}
	}()

	ClusterService().DelayStartFunc(func() {
		ClusterService().SetIngressStatusAggregated(selectedCluster, true)
	})
	return watcher
}

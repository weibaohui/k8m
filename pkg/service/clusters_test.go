package service

import (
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

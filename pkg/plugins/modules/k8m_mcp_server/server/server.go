package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/duke-git/lancet/v2/slice"
	mcp2 "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/weibaohui/k8m/pkg/comm/utils"
	"github.com/weibaohui/k8m/pkg/constants"
	"github.com/weibaohui/k8m/pkg/flag"
	"github.com/weibaohui/k8m/pkg/models"
	mcpModels "github.com/weibaohui/k8m/pkg/plugins/modules/mcp_runtime/models"
	"github.com/weibaohui/k8m/pkg/plugins/modules/mcp_runtime/service"
	"github.com/weibaohui/k8m/pkg/response"
	k8mservice "github.com/weibaohui/k8m/pkg/service"
	"github.com/weibaohui/kom/mcp"
	"github.com/weibaohui/kom/mcp/tools"
	komClusterTools "github.com/weibaohui/kom/mcp/tools/cluster"
	"k8s.io/klog/v2"
)

func Adapt(fn func() http.Handler) response.HandlerFunc {
	return func(c *response.Context) {
		handler := fn()
		handler.ServeHTTP(c.Writer, c.Request)
	}
}

func extractKey(path string) string {
	parts := strings.Split(path, "/")
	endpoints := []string{"sse", "message"}
	if len(parts) >= 5 && parts[1] == "mcp" && parts[2] == "k8m" && slice.Contain(endpoints, parts[4]) {
		return parts[3]
	}
	return ""
}

// mcpAuthContext 将 mcpKey 或 Authorization 换成登录用户名。凭证值只参与校验，不能进入日志。
func mcpAuthContext(ctx context.Context, r *http.Request) context.Context {
	newCtx := context.Background()

	mcpKey := extractKey(r.URL.Path)
	if mcpKey != "" {
		username, err := service.McpService().GetUserByMCPKey(mcpKey)
		if err != nil {
			klog.V(6).Infof("Failed to extract username from mcpKey: %v", err)
		}
		if username != "" {
			newCtx = context.WithValue(newCtx, constants.JwtUserName, username)
			return newCtx
		}
	}

	auth := r.Header.Get("Authorization")
	if after, ok := strings.CutPrefix(auth, "Bearer "); ok {
		auth = after
	}
	if username, err := k8mservice.TokenService().Validate(strings.TrimSpace(auth)); err == nil {
		klog.V(6).Infof("Extracted username from token: %v", username)
		newCtx = context.WithValue(newCtx, constants.JwtUserName, username)
	} else {
		klog.V(6).Infof("Failed to extract username from token: %v", err)
	}
	return newCtx
}

// createServerConfig 返回一个配置了会话凭证用户名提取、工具调用日志钩子及相关服务器和 SSE 选项的 MCP 服务器配置。
// 支持两种传递认证的方式，一是将mcpKey作为路径参数传递，二是将会话token作为Authorization头部传递。
func createServerConfig(basePath string) *mcp.ServerConfig {
	cfg := flag.Init()

	ctxFn := func(ctx context.Context, r *http.Request) context.Context {
		return mcpAuthContext(ctx, r)
	}

	var errFn = func(ctx context.Context, id any, method mcp2.MCPMethod, message any, err error) {
		if request, ok := message.(*mcp2.CallToolRequest); ok {
			errStr := fmt.Sprintf("%v", err)
			host := service.McpService().Host()
			toolName := request.Params.Name
			serverName := host.GetServerNameByToolName(toolName)
			parameters := request.Params.Arguments
			resultInfo := mcpModels.MCPToolCallResult{
				ToolName:   toolName,
				Parameters: parameters,
				Result:     errStr,
				Error:      errStr,
			}
			host.LogToolExecution(ctx, toolName, serverName, parameters, resultInfo, 1)
		}
	}

	var actFn = func(ctx context.Context, id any, request *mcp2.CallToolRequest, result any) {
		klog.V(8).Infof("CallToolRequest: %v", utils.ToJSON(request))
		host := service.McpService().Host()
		toolName := request.Params.Name
		serverName := host.GetServerNameByToolName(toolName)
		parameters := request.Params.Arguments
		var resultStr string
		var errStr string
		resultStr = utils.ToJSON(result)
		if res, ok := result.(*mcp2.CallToolResult); ok && res.IsError {
			errStr = resultStr
		}

		resultInfo := mcpModels.MCPToolCallResult{
			ToolName:   toolName,
			Parameters: parameters,
			Result:     resultStr,
			Error:      errStr,
		}
		host.LogToolExecution(ctx, toolName, serverName, parameters, resultInfo, 1)
	}

	hooks := &server.Hooks{
		OnError:         []server.OnErrorHookFunc{errFn},
		OnAfterCallTool: []server.OnAfterCallToolFunc{actFn},
	}

	return &mcp.ServerConfig{
		Name:    "k8m mcp server",
		Version: cfg.Version,
		ServerOptions: []server.ServerOption{
			server.WithResourceCapabilities(false, false),
			server.WithPromptCapabilities(false),
			server.WithLogging(),
			server.WithHooks(hooks),
		},
		SSEOption: []server.SSEOption{
			server.WithDynamicBasePath(func(r *http.Request, sessionID string) string {
				key := extractKey(r.URL.Path)
				if key == "" {
					return basePath
				}
				return basePath + "/" + key
			}),
			server.WithStaticBasePath(basePath),
			server.WithSSEContextFunc(ctxFn),
		},
		AuthKey: constants.JwtUserName,
	}
}

// requirePlatformAdmin 校验 MCP 调用者是否为平台管理员。
// 集群注册/注销等同于平台级集群管理操作，必须与后台管理接口使用同一权限边界。
func requirePlatformAdmin(ctx context.Context) (string, error) {
	username, _ := ctx.Value(constants.JwtUserName).(string)
	if username == "" {
		return "", fmt.Errorf("未认证：请通过mcpKey或Authorization携带有效凭证")
	}
	if !k8mservice.UserService().IsUserPlatformAdmin(username) {
		return "", fmt.Errorf("禁止操作：需要平台管理员权限")
	}
	return username, nil
}

func secureRegisterClusterHandler(ctx context.Context, request mcp2.CallToolRequest) (*mcp2.CallToolResult, error) {
	if _, err := requirePlatformAdmin(ctx); err != nil {
		return tools.ErrorResult(err), nil
	}
	clusterID := strings.TrimSpace(request.GetString("cluster_id", ""))
	kubeconfigContent := request.GetString("kubeconfig_content", "")
	if clusterID == "" || kubeconfigContent == "" {
		return tools.ErrorResult(fmt.Errorf("MCP仅支持cluster_id和kubeconfig_content参数")), nil
	}
	clusterConfig, err := k8mservice.ClusterService().RegisterKubeconfigByID(clusterID, kubeconfigContent)
	if err != nil {
		return tools.ErrorResult(fmt.Errorf("注册集群 %s 失败: %w", clusterID, err)), nil
	}
	return tools.TextResult(map[string]any{
		"message":             fmt.Sprintf("Successfully registered cluster %s", clusterID),
		"cluster_id":          clusterID,
		"platform_cluster_id": clusterConfig.GetClusterID(),
	}, nil)
}

func secureUnregisterClusterHandler(ctx context.Context, request mcp2.CallToolRequest) (*mcp2.CallToolResult, error) {
	if _, err := requirePlatformAdmin(ctx); err != nil {
		return tools.ErrorResult(err), nil
	}
	clusterID := strings.TrimSpace(request.GetString("cluster_id", ""))
	if clusterID == "" {
		return tools.ErrorResult(fmt.Errorf("cluster_id is required")), nil
	}
	if !k8mservice.ClusterService().UnregisterByRootID(clusterID) {
		return komClusterTools.UnregisterClusterHandler(ctx, request)
	}
	return tools.TextResult(map[string]any{
		"message":    fmt.Sprintf("Successfully unregistered cluster %s", clusterID),
		"cluster_id": clusterID,
	}, nil)
}

// SecureRegisterClusterTool 只声明 MCP 注册入口实际支持的参数，避免路径型输入看起来仍然可用。
func SecureRegisterClusterTool() mcp2.Tool {
	return mcp2.NewTool(
		"register_k8s_cluster",
		mcp2.WithDescription("使用kubeconfig内容注册新的Kubernetes集群 / Register a Kubernetes cluster from kubeconfig content"),
		mcp2.WithTitleAnnotation("Register Cluster"),
		mcp2.WithDestructiveHintAnnotation(true),
		mcp2.WithString("cluster_id", mcp2.Required(), mcp2.Description("集群的唯一标识符 / Unique identifier for the cluster")),
		mcp2.WithString("kubeconfig_content", mcp2.Required(), mcp2.Description("kubeconfig内容 / Kubeconfig content")),
	)
}

func SaveYamlTemplateTool() mcp2.Tool {
	return mcp2.NewTool(
		"save_k8s_yaml_template",
		mcp2.WithDescription("保存Yaml为模版"),
		mcp2.WithTitleAnnotation("Save YAML Template"),
		mcp2.WithDestructiveHintAnnotation(true),
		mcp2.WithString("cluster", mcp2.Description("模板适配集群（可为空）")),
		mcp2.WithString("yaml", mcp2.Required(), mcp2.Description("yaml模板内容，文本类型")),
		mcp2.WithString("name", mcp2.Description("模板名称")),
	)
}

func SaveYamlTemplateToolHandler(ctx context.Context, request mcp2.CallToolRequest) (*mcp2.CallToolResult, error) {
	username, ok := ctx.Value(constants.JwtUserName).(string)
	if !ok || username == "" {
		return tools.ErrorResult(fmt.Errorf("未认证：请通过mcpKey或Authorization携带有效凭证")), nil
	}

	cluster := request.GetString("cluster", "")
	yaml := request.GetString("yaml", "")
	name := request.GetString("name", "")

	ct := models.CustomTemplate{
		Name:      name,
		Content:   yaml,
		Kind:      "",
		Cluster:   cluster,
		IsGlobal:  false,
		CreatedBy: username,
	}
	err := ct.Save(nil)
	if err != nil {
		return nil, err
	}
	return tools.TextResult("保存成功", nil)
}

func GetMcpSSEServer() *server.SSEServer {
	sc := createServerConfig("/mcp/k8m")
	serv := mcp.GetMCPServerWithOption(sc)
	serv.AddTool(SecureRegisterClusterTool(), secureRegisterClusterHandler)
	serv.AddTool(komClusterTools.UnregisterCluster(), secureUnregisterClusterHandler)
	serv.AddTool(SaveYamlTemplateTool(), SaveYamlTemplateToolHandler)
	return mcp.GetMCPSSEServerWithServerAndOption(serv, sc)
}

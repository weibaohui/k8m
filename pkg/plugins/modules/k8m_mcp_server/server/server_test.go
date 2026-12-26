package server

import (
	"bytes"
	"context"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcp2 "github.com/mark3labs/mcp-go/mcp"
	"github.com/weibaohui/k8m/internal/dao"
	"github.com/weibaohui/k8m/pkg/constants"
	pkgflag "github.com/weibaohui/k8m/pkg/flag"
	"github.com/weibaohui/k8m/pkg/models"
	"github.com/weibaohui/k8m/pkg/service"
	"k8s.io/klog/v2"
)

func setupServerTestDB(t *testing.T) {
	t.Helper()
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("SQLITE_PATH", t.TempDir()+"/k8m-mcp-server-test.db")
	t.Setenv("ENABLE_TEMP_ADMIN", "true")
	t.Setenv("ADMIN_USERNAME", "admin")

	cfg := pkgflag.Init()
	cfg.EnableTempAdmin = true
	cfg.AdminUserName = "admin"
	db := dao.DB()
	if err := db.AutoMigrate(&models.User{}, &models.UserGroup{}, &models.UserSession{}, &models.CustomTemplate{}); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	if err := db.Exec("DELETE FROM users; DELETE FROM user_groups; DELETE FROM user_sessions; DELETE FROM custom_templates;").Error; err != nil {
		t.Fatalf("清理测试数据失败: %v", err)
	}
	if err := db.Create(&models.User{Username: "alice"}).Error; err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}
	if err := db.Model(&models.User{}).Where("username = ?", "alice").Update("group_names", "users").Error; err != nil {
		t.Fatalf("绑定普通用户组失败: %v", err)
	}
}

func toolRequest(name string, arguments map[string]any) mcp2.CallToolRequest {
	request := mcp2.CallToolRequest{}
	request.Params.Name = name
	request.Params.Arguments = arguments
	return request
}

func contextForUser(username string) context.Context {
	if username == "" {
		return context.Background()
	}
	return context.WithValue(context.Background(), constants.JwtUserName, username)
}

func assertToolError(t *testing.T, result *mcp2.CallToolResult, want string) {
	t.Helper()
	if result == nil || !result.IsError {
		t.Fatalf("请求应被拒绝")
	}
	if len(result.Content) == 0 || !strings.Contains(result.Content[0].(mcp2.TextContent).Text, want) {
		t.Fatalf("错误信息应包含 %q，实际: %#v", want, result)
	}
}

func TestRegisterAndUnregisterToolsRequirePlatformAdmin(t *testing.T) {
	setupServerTestDB(t)

	registerArgs := map[string]any{
		"cluster_id":         "unauthorized",
		"kubeconfig_content": "apiVersion: v1\nkind: Config\n",
	}
	result, _ := secureRegisterClusterHandler(contextForUser(""), toolRequest("register_k8s_cluster", registerArgs))
	assertToolError(t, result, "未认证")
	result, _ = secureRegisterClusterHandler(contextForUser("alice"), toolRequest("register_k8s_cluster", registerArgs))
	assertToolError(t, result, "平台管理员")

	unregisterArgs := map[string]any{"cluster_id": "unauthorized"}
	result, _ = secureUnregisterClusterHandler(contextForUser(""), toolRequest("unregister_k8s_cluster", unregisterArgs))
	assertToolError(t, result, "未认证")
	result, _ = secureUnregisterClusterHandler(contextForUser("alice"), toolRequest("unregister_k8s_cluster", unregisterArgs))
	assertToolError(t, result, "平台管理员")
}

func TestUnauthenticatedRegisterToolCannotTriggerSSRF(t *testing.T) {
	setupServerTestDB(t)

	var result *mcp2.CallToolResult
	var requests int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	kubeconfig := "apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: " + target.URL + "\n    insecure-skip-tls-verify: true\n  name: attacker\ncontexts:\n- context:\n    cluster: attacker\n    user: attacker\n  name: attacker\ncurrent-context: attacker\nusers:\n- name: attacker\n  user:\n    token: test-token\n"
	args := map[string]any{"cluster_id": "ssrf", "kubeconfig_content": kubeconfig}
	result, _ = secureRegisterClusterHandler(contextForUser(""), toolRequest("register_k8s_cluster", args))
	assertToolError(t, result, "未认证")

	if requests != 0 {
		t.Fatalf("未认证调用不应触发目标请求，实际触发 %d 次", requests)
	}
}

func TestSaveYamlTemplateRequiresAuthenticatedUser(t *testing.T) {
	setupServerTestDB(t)
	args := map[string]any{"name": "test-template", "yaml": "kind: ConfigMap\n", "cluster": ""}

	var result *mcp2.CallToolResult
	result, _ = SaveYamlTemplateToolHandler(contextForUser(""), toolRequest("save_k8s_yaml_template", args))
	assertToolError(t, result, "未认证")

	var count int64
	if err := dao.DB().Model(&models.CustomTemplate{}).Count(&count).Error; err != nil {
		t.Fatalf("统计模板失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("匿名调用不应写库，实际 %d 条", count)
	}

	result, err := SaveYamlTemplateToolHandler(contextForUser("admin"), toolRequest("save_k8s_yaml_template", args))
	if err != nil || result == nil || result.IsError {
		t.Fatalf("认证用户保存模板应成功: result=%#v err=%v", result, err)
	}
	var template models.CustomTemplate
	if err := dao.DB().Where("name = ?", "test-template").First(&template).Error; err != nil {
		t.Fatalf("认证模板未保存: %v", err)
	}
	if template.CreatedBy != "admin" {
		t.Fatalf("模板创建者应为 admin，实际 %q", template.CreatedBy)
	}
}

func TestMCPSSEDoesNotLogAuthorizationToken(t *testing.T) {
	setupServerTestDB(t)
	token, err := service.UserService().GenerateUserToken("admin", time.Hour, "test", "")
	if err != nil {
		t.Fatalf("生成测试会话失败: %v", err)
	}

	var logs bytes.Buffer
	_ = flag.Set("v", "6")
	klog.SetOutput(&logs)
	klog.SetOutputBySeverity("INFO", &logs)
	klog.LogToStderr(false)
	defer func() {
		klog.SetOutput(os.Stderr)
		klog.SetOutputBySeverity("INFO", os.Stderr)
		klog.LogToStderr(true)
		_ = flag.Set("v", "0")
	}()

	request := httptest.NewRequest(http.MethodGet, "/mcp/k8m/sse", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	mcpAuthContext(context.Background(), request)
	klog.Flush()

	logOutput := logs.String()
	if !strings.Contains(logOutput, "Extracted username") {
		t.Fatalf("测试未覆盖凭证解析日志，实际: %q", logOutput)
	}
	if strings.Contains(logOutput, token) || strings.Contains(logOutput, "Authorization:") {
		t.Fatalf("MCP日志不得记录Authorization凭证: %q", logOutput)
	}
}

func TestSecureRegisterToolSchemaMatchesHandler(t *testing.T) {
	tool := SecureRegisterClusterTool()
	if tool.Name != "register_k8s_cluster" {
		t.Fatalf("工具名称不正确: %s", tool.Name)
	}
	properties := tool.InputSchema.Properties
	if len(properties) != 2 {
		t.Fatalf("schema应只声明cluster_id和kubeconfig_content，实际 %#v", properties)
	}
	if _, ok := properties["kubeconfig_path"]; ok {
		t.Fatal("处理器不支持kubeconfig_path，schema不得声明该参数")
	}
	required := map[string]bool{}
	for _, name := range tool.InputSchema.Required {
		required[name] = true
	}
	for _, name := range []string{"cluster_id", "kubeconfig_content"} {
		if !required[name] {
			t.Fatalf("schema应将 %s 标记为required", name)
		}
	}
}

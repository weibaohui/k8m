package models

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/weibaohui/k8m/internal/dao"
	"github.com/weibaohui/k8m/pkg/comm/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newMcpKeyTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/mcp_keys_test.db"), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&McpKey{}); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	return db
}

func TestLegacyMCPKeyMigrationRotatesAndPreservesSession(t *testing.T) {
	db := newMcpKeyTestDB(t)
	oldKey := "0s7l1vc2"
	newKey, err := utils.GenerateSecureToken()
	if err != nil {
		t.Fatalf("生成新密钥失败: %v", err)
	}
	if err := db.Create(&McpKey{Username: "alice", McpKey: oldKey, Enabled: true}).Error; err != nil {
		t.Fatalf("创建旧密钥失败: %v", err)
	}
	if err := db.Create(&McpKey{Username: "bob", McpKey: newKey, Enabled: true}).Error; err != nil {
		t.Fatalf("创建新密钥失败: %v", err)
	}

	if err := MigrateLegacyMCPKeysWithDB(db); err != nil {
		t.Fatalf("迁移旧密钥失败: %v", err)
	}

	var key McpKey
	if err := db.First(&key).Error; err != nil {
		t.Fatalf("读取迁移密钥失败: %v", err)
	}
	if key.McpKey == oldKey || len(key.McpKey) < 64 {
		t.Fatalf("新密钥应轮换为高熵值，实际长度 %d", len(key.McpKey))
	}
	if key.LegacyMcpKeyHash != utils.SHA256Hex(oldKey) || key.LegacyMcpKeyHash == oldKey {
		t.Fatalf("旧密钥应只保存哈希，实际 %q", key.LegacyMcpKeyHash)
	}
	if !key.LegacyMcpKeyExpiresAt.After(time.Now().Add(29 * 24 * time.Hour)) {
		t.Fatalf("旧密钥宽限期不足: %v", key.LegacyMcpKeyExpiresAt)
	}

	var newRecord McpKey
	if err := db.Where("username = ?", "bob").First(&newRecord).Error; err != nil {
		t.Fatalf("读取新密钥失败: %v", err)
	}
	if newRecord.McpKey != newKey || !newRecord.LegacyMcpKeyExpiresAt.IsZero() {
		t.Fatalf("新签发高熵密钥不应被迁移: %#v", newRecord)
	}

	owner, err := (&McpKey{}).GetOwnerByValueWithDB(db, oldKey, time.Now())
	if err != nil || owner != "alice" {
		t.Fatalf("迁移期旧密钥应继续可用: owner=%q err=%v", owner, err)
	}
	owner, err = (&McpKey{}).GetOwnerByValueWithDB(db, key.McpKey, time.Now())
	if err != nil || owner != "alice" {
		t.Fatalf("新密钥应可用: owner=%q err=%v", owner, err)
	}
	owner, err = (&McpKey{}).GetOwnerByValueWithDB(db, oldKey, key.LegacyMcpKeyExpiresAt.Add(time.Minute))
	if err == nil {
		t.Fatalf("宽限期后旧密钥应失效，实际返回 %q", owner)
	}
	if err := MigrateLegacyMCPKeysWithDB(db); err != nil {
		t.Fatalf("重复迁移失败: %v", err)
	}
	var after McpKey
	if err := db.First(&after).Error; err != nil {
		t.Fatalf("重复迁移后读取失败: %v", err)
	}
	if after.McpKey != key.McpKey || after.LegacyMcpKeyHash != key.LegacyMcpKeyHash {
		t.Fatalf("迁移必须幂等")
	}
	var newAfter McpKey
	if err := db.Where("username = ?", "bob").First(&newAfter).Error; err != nil {
		t.Fatalf("重复迁移后读取新密钥失败: %v", err)
	}
	if newAfter.McpKey != newKey {
		t.Fatalf("连续迁移后新签发密钥不应变化")
	}
}

func TestLegacyMCPKeyMigrationDoesNotLogCredential(t *testing.T) {
	var logs bytes.Buffer
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/mcp-key-log-test.db"), &gorm.Config{
		Logger: logger.New(log.New(&logs, "", 0), logger.Config{LogLevel: logger.Info}),
	})
	if err != nil {
		t.Fatalf("打开日志测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&McpKey{}); err != nil {
		t.Fatalf("迁移测试表失败: %v", err)
	}
	oldKey := "0s7l1vc2"
	credentialSafeSession(db).Create(&McpKey{Username: "alice", McpKey: oldKey, Enabled: true})
	if err := MigrateLegacyMCPKeysWithDB(db); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}

	var migrated McpKey
	if err := db.First(&migrated).Error; err != nil {
		t.Fatalf("读取迁移结果失败: %v", err)
	}
	logOutput := logs.String()
	for _, secret := range []string{oldKey, migrated.McpKey} {
		if strings.Contains(logOutput, secret) {
			t.Fatalf("迁移日志不应包含路径密钥: %s", logOutput)
		}
	}
	if strings.Contains(logOutput, "INSERT INTO") || strings.Contains(logOutput, "UPDATE") {
		t.Fatalf("凭证迁移应使用静默日志会话: %s", logOutput)
	}
}

func TestMCPKeyDeleteIsOwnershipScoped(t *testing.T) {
	db := newMcpKeyTestDB(t)
	aliceKey := &McpKey{Username: "alice", McpKey: "alice-key", Jwt: "alice-token", Enabled: true}
	bobKey := &McpKey{Username: "bob", McpKey: "bob-key", Jwt: "bob-token", Enabled: true}
	if err := db.Create(aliceKey).Error; err != nil {
		t.Fatalf("创建alice密钥失败: %v", err)
	}
	if err := db.Create(bobKey).Error; err != nil {
		t.Fatalf("创建bob密钥失败: %v", err)
	}

	if _, err := (&McpKey{}).DeleteOwnedWithDB(db, "1", "bob"); err == nil {
		t.Fatal("bob不应删除alice的MCP密钥")
	}
	var count int64
	if err := db.Model(&McpKey{}).Where("id = ?", aliceKey.ID).Count(&count).Error; err != nil {
		t.Fatalf("查询alice密钥失败: %v", err)
	}
	if count != 1 {
		t.Fatal("alice密钥被越权删除")
	}

	deleted, err := (&McpKey{}).DeleteOwnedWithDB(db, "2", "bob")
	if err != nil || deleted.Jwt != "bob-token" {
		t.Fatalf("bob删除自己的密钥应成功: key=%#v err=%v", deleted, err)
	}
}

func TestMCPKeyCreationUsesSilentSQLLogger(t *testing.T) {
	var logs bytes.Buffer
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/mcp-key-create-log-test.db"), &gorm.Config{
		Logger: logger.New(log.New(&logs, "", 0), logger.Config{LogLevel: logger.Info}),
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&McpKey{}); err != nil {
		t.Fatalf("迁移测试表失败: %v", err)
	}
	key := &McpKey{Username: "alice", McpKey: "k8m_credential", Jwt: "session-token-credential", Enabled: true}
	if err := key.SaveWithDB(db, &dao.Params{UserName: "alice"}); err != nil {
		t.Fatalf("创建密钥失败: %v", err)
	}

	logOutput := logs.String()
	for _, secret := range []string{key.McpKey, key.Jwt} {
		if strings.Contains(logOutput, secret) {
			t.Fatalf("创建日志不应包含凭证: %s", logOutput)
		}
	}
	if strings.Contains(logOutput, "INSERT INTO") {
		t.Fatalf("凭证创建应使用静默日志会话: %s", logOutput)
	}
}

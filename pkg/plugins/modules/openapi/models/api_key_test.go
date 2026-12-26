package models

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/weibaohui/k8m/internal/dao"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestAPIKeyDeleteIsOwnershipScoped(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/api_keys_test.db"), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&ApiKey{}); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	aliceKey := &ApiKey{Username: "alice", Key: "alice-token"}
	bobKey := &ApiKey{Username: "bob", Key: "bob-token"}
	if err := db.Create(aliceKey).Error; err != nil {
		t.Fatalf("创建alice密钥失败: %v", err)
	}
	if err := db.Create(bobKey).Error; err != nil {
		t.Fatalf("创建bob密钥失败: %v", err)
	}

	if _, err := (&ApiKey{}).DeleteOwnedWithDB(db, "1", "bob"); err == nil {
		t.Fatal("bob不应删除alice的API密钥")
	}
	var count int64
	if err := db.Model(&ApiKey{}).Where("id = ?", aliceKey.ID).Count(&count).Error; err != nil {
		t.Fatalf("查询alice密钥失败: %v", err)
	}
	if count != 1 {
		t.Fatal("alice密钥被越权删除")
	}

	deleted, err := (&ApiKey{}).DeleteOwnedWithDB(db, "2", "bob")
	if err != nil || deleted.Key != "bob-token" {
		t.Fatalf("bob删除自己的密钥应成功: key=%#v err=%v", deleted, err)
	}
}

func TestAPIKeyCreationUsesSilentSQLLogger(t *testing.T) {
	var logs bytes.Buffer
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/api-key-create-log-test.db"), &gorm.Config{
		Logger: logger.New(log.New(&logs, "", 0), logger.Config{LogLevel: logger.Info}),
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&ApiKey{}); err != nil {
		t.Fatalf("迁移测试表失败: %v", err)
	}
	key := &ApiKey{Username: "alice", Key: "session-token-credential"}
	if err := key.SaveWithDB(db, &dao.Params{UserName: "alice"}); err != nil {
		t.Fatalf("创建密钥失败: %v", err)
	}

	logOutput := logs.String()
	if strings.Contains(logOutput, key.Key) {
		t.Fatalf("创建日志不应包含会话token: %s", logOutput)
	}
	if strings.Contains(logOutput, "INSERT INTO") {
		t.Fatalf("凭证创建应使用静默日志会话: %s", logOutput)
	}
}

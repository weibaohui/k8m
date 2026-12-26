package models

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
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

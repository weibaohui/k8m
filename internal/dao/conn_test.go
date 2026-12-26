package dao

import (
	"bytes"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestDBLoggerParameterizesCredentialValues(t *testing.T) {
	config := newDBLoggerConfig()
	if !config.ParameterizedQueries {
		t.Fatal("全局数据库日志必须启用参数化查询")
	}

	var logs bytes.Buffer
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: newDBLogger(&logs)})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := db.Exec("CREATE TABLE secrets (value text)").Error; err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	credential := "session-token-credential"
	if err := db.Exec("INSERT INTO secrets (value) VALUES (?)", credential).Error; err != nil {
		t.Fatalf("插入失败: %v", err)
	}
	if strings.Contains(logs.String(), credential) {
		t.Fatalf("凭证不应进入数据库日志: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "INSERT INTO secrets (value) VALUES (?)") {
		t.Fatalf("日志应保留SQL占位符: %s", logs.String())
	}
}

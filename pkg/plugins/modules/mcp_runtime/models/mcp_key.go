package models

import (
	"time"

	"github.com/weibaohui/k8m/internal/dao"
	"github.com/weibaohui/k8m/pkg/comm/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const legacyMCPKeyGracePeriod = 30 * 24 * time.Hour

type McpKey struct {
	ID                    uint      `gorm:"primaryKey;autoIncrement" json:"id,omitempty"`
	Username              string    `gorm:"size:255;index:idx_mcp_key_username;not null" json:"username,omitempty"`
	McpKey                string    `gorm:"type:text" json:"mcp_key,omitempty"`
	LegacyMcpKeyHash      string    `gorm:"type:text" json:"-"`
	LegacyMcpKeyExpiresAt time.Time `json:"legacy_mcp_key_expires_at,omitempty"`
	Description           string    `gorm:"type:text" json:"description,omitempty"`
	Enabled               bool      `gorm:"default:true" json:"enabled,omitempty"`
	Jwt                   string    `gorm:"type:text" json:"jwt"`
	LastUsedAt            time.Time `json:"last_used_at,omitempty"`
	CreatedAt             time.Time `json:"created_at,omitempty" gorm:"<-:create"`
	UpdatedAt             time.Time `json:"updated_at,omitempty"`
	CreatedBy             string    `gorm:"size:255" json:"created_by,omitempty"`
}

func (c *McpKey) List(params *dao.Params, queryFuncs ...func(*gorm.DB) *gorm.DB) ([]*McpKey, int64, error) {
	return dao.GenericQuery(params, c, queryFuncs...)
}

func (c *McpKey) Save(params *dao.Params, queryFuncs ...func(*gorm.DB) *gorm.DB) error {
	return c.SaveWithDB(credentialSafeSession(dao.DB()), params, queryFuncs...)
}

func (c *McpKey) SaveWithDB(db *gorm.DB, params *dao.Params, queryFuncs ...func(*gorm.DB) *gorm.DB) error {
	if params == nil {
		params = &dao.Params{Queries: make(map[string]any)}
	}
	if c.CreatedBy == "" && params.UserName != "" {
		c.CreatedBy = params.UserName
	}
	db = credentialSafeSession(db).Model(c)
	for _, queryFunc := range queryFuncs {
		db = queryFunc(db)
	}
	return db.Save(c).Error
}

func (c *McpKey) Delete(params *dao.Params, ids string, queryFuncs ...func(*gorm.DB) *gorm.DB) error {
	return dao.GenericDelete(params, c, utils.ToInt64Slice(ids), queryFuncs...)
}

func (c *McpKey) GetOne(params *dao.Params, queryFuncs ...func(*gorm.DB) *gorm.DB) (*McpKey, error) {
	return dao.GenericGetOne(params, c, queryFuncs...)
}

// credentialSafeSession 关闭凭证表的 SQL 参数日志，避免新密钥或会话 token 进入 stdout。
func credentialSafeSession(db *gorm.DB) *gorm.DB {
	return db.Session(&gorm.Session{Logger: logger.Discard})
}

// DeleteOwnedWithDB 只允许删除当前用户拥有的密钥，防止横向越权删除并撤销他人会话。
func (c *McpKey) DeleteOwnedWithDB(db *gorm.DB, id, username string) (*McpKey, error) {
	var key McpKey
	if err := db.Where("id = ? AND username = ?", id, username).First(&key).Error; err != nil {
		return nil, err
	}
	if err := db.Delete(&key).Error; err != nil {
		return nil, err
	}
	return &key, nil
}

// GetOwnerByValueWithDB 支持新密钥和迁移期旧密钥，旧密钥只在宽限期内可用。
func (c *McpKey) GetOwnerByValueWithDB(db *gorm.DB, value string, now time.Time) (string, error) {
	if value == "" {
		return "", gorm.ErrRecordNotFound
	}
	legacyHash := utils.SHA256Hex(value)
	var key McpKey
	err := db.Where(
		"mcp_key = ? OR (legacy_mcp_key_hash = ? AND legacy_mcp_key_expires_at > ?)",
		value, legacyHash, now,
	).First(&key).Error
	if err != nil {
		return "", err
	}
	if key.Username == "" || !key.Enabled {
		return "", gorm.ErrRecordNotFound
	}
	return key.Username, nil
}

// MigrateLegacyMCPKeysWithDB 将旧 8 位路径密钥轮换为高熵密钥。
// 旧值只保留哈希并设置宽限期，保证升级中的存量会话不断开，同时降低可猜测性和留存风险。
func MigrateLegacyMCPKeysWithDB(db *gorm.DB) error {
	db = credentialSafeSession(db)
	var keys []*McpKey
	if err := db.Where("mcp_key <> '' AND (legacy_mcp_key_hash = '' OR legacy_mcp_key_hash IS NULL)").Find(&keys).Error; err != nil {
		return err
	}
	now := time.Now()
	for _, key := range keys {
		if !isLegacyMcpKey(key.McpKey) {
			continue
		}
		legacyHash := utils.SHA256Hex(key.McpKey)
		newKey, err := utils.GenerateSecureToken()
		if err != nil {
			return err
		}
		result := db.Model(&McpKey{}).Where(
			"id = ? AND mcp_key = ? AND (legacy_mcp_key_hash = '' OR legacy_mcp_key_hash IS NULL)",
			key.ID, key.McpKey,
		).Updates(map[string]any{
			"mcp_key":                   newKey,
			"legacy_mcp_key_hash":       legacyHash,
			"legacy_mcp_key_expires_at": now.Add(legacyMCPKeyGracePeriod),
		})
		if err := result.Error; err != nil {
			return err
		}
		if result.RowsAffected == 0 {
			continue
		}
	}
	return nil
}

// isLegacyMcpKey 旧版路径密钥固定为 8 位小写字母数字；新版凭证始终为 256 位 token。
func isLegacyMcpKey(value string) bool {
	return len(value) == 8
}

// MigrateLegacyMCPKeys 使用应用数据库执行旧 MCP 密钥迁移。
func MigrateLegacyMCPKeys() error {
	return MigrateLegacyMCPKeysWithDB(dao.DB())
}

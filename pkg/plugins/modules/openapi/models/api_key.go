package models

import (
	"time"

	"github.com/weibaohui/k8m/internal/dao"
	"github.com/weibaohui/k8m/pkg/comm/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type ApiKey struct {
	ID          uint      `gorm:"primaryKey;autoIncrement" json:"id,omitempty"`                           // 主键ID
	Username    string    `gorm:"size:255;index:idx_api_key_username;not null" json:"username,omitempty"` // 用户名
	Key         string    `gorm:"type:text" json:"key,omitempty"`                                         // API密钥值，未来可通过比对做校验，可校验是否用户签发，可阻止失效
	Description string    `gorm:"type:text" json:"description,omitempty"`                                 // 密钥描述信息
	ExpiresAt   time.Time `json:"expires_at,omitempty"`                                                   // 过期时间
	CreatedAt   time.Time `json:"created_at,omitempty" gorm:"<-:create"`                                  // 创建时间
	UpdatedAt   time.Time `json:"updated_at,omitempty"`                                                   // 更新时间
	CreatedBy   string    `gorm:"size:255" json:"created_by,omitempty"`                                   // 创建人
}

func (c *ApiKey) List(params *dao.Params, queryFuncs ...func(*gorm.DB) *gorm.DB) ([]*ApiKey, int64, error) {
	return dao.GenericQuery(params, c, queryFuncs...)
}

func (c *ApiKey) Save(params *dao.Params, queryFuncs ...func(*gorm.DB) *gorm.DB) error {
	return c.SaveWithDB(dao.DB(), params, queryFuncs...)
}

func (c *ApiKey) SaveWithDB(db *gorm.DB, params *dao.Params, queryFuncs ...func(*gorm.DB) *gorm.DB) error {
	if params == nil {
		params = &dao.Params{Queries: make(map[string]any)}
	}
	if c.CreatedBy == "" && params.UserName != "" {
		c.CreatedBy = params.UserName
	}
	db = db.Session(&gorm.Session{Logger: logger.Discard}).Model(c)
	for _, queryFunc := range queryFuncs {
		db = queryFunc(db)
	}
	return db.Save(c).Error
}

func (c *ApiKey) Delete(params *dao.Params, ids string, queryFuncs ...func(*gorm.DB) *gorm.DB) error {
	return dao.GenericDelete(params, c, utils.ToInt64Slice(ids), queryFuncs...)
}

func (c *ApiKey) GetOne(params *dao.Params, queryFuncs ...func(*gorm.DB) *gorm.DB) (*ApiKey, error) {
	return dao.GenericGetOne(params, c, queryFuncs...)
}

// DeleteOwnedWithDB 只允许删除当前用户拥有的 API 密钥，防止横向越权删除并撤销他人会话。
func (c *ApiKey) DeleteOwnedWithDB(db *gorm.DB, id, username string) (*ApiKey, error) {
	var key ApiKey
	if err := db.Where("id = ? AND username = ?", id, username).First(&key).Error; err != nil {
		return nil, err
	}
	if err := db.Delete(&key).Error; err != nil {
		return nil, err
	}
	return &key, nil
}

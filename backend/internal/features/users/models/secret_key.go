package users_models

import "time"

// SecretKey is the pre-rotation master secret. It is imported once as the
// legacy MasterKey and deleted when that key is retired.
type SecretKey struct {
	Secret string `gorm:"column:secret"`
}

func (SecretKey) TableName() string {
	return "secret_keys"
}

// MasterKey is one key of the master key ring; Secret is nil for a key
// supplied through the environment.
type MasterKey struct {
	KeyID       string     `gorm:"column:key_id;primaryKey"`
	Secret      *string    `gorm:"column:secret"`
	Legacy      bool       `gorm:"column:legacy"`
	Active      bool       `gorm:"column:active"`
	CreatedAt   time.Time  `gorm:"column:created_at"`
	ActivatedAt *time.Time `gorm:"column:activated_at"`
}

func (MasterKey) TableName() string {
	return "master_keys"
}

package db

import (
	"github.com/0glabs/0g-serving-broker/inference/config"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

type DB struct {
	db *gorm.DB

	// OnRequestsPruned is set at startup when the instance exports metrics.
	OnRequestsPruned func(int64)
}

// NewTestDB wraps an existing gorm.DB for testing.
func NewTestDB(gdb *gorm.DB) *DB {
	return &DB{db: gdb}
}

func NewDB(conf *config.Config) (*DB, error) {
	db, err := gorm.Open(mysql.Open(conf.Database.DSN), &gorm.Config{
		NamingStrategy: schema.NamingStrategy{
			SingularTable: true,
		},
	})
	if err != nil {
		return nil, err
	}
	return &DB{db: db}, nil
}

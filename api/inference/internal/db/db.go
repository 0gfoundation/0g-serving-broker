package db

import (
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

type DB struct {
	db           *gorm.DB
	routedImages bool
	resultTTL    time.Duration
	routedVideo  bool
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
	d := &DB{db: db}
	if conf.Service.RoutedMediaEnabled() {
		switch conf.Service.Type {
		case constant.ServiceTypeImageEditing, constant.ServiceTypeTextToImage:
			d.routedImages = true
			d.resultTTL = conf.Async.ResultTTL
		case constant.ServiceTypeVideoGeneration:
			d.routedVideo = true
		}
	}
	return d, nil
}

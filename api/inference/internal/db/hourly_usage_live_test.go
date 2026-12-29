package db

import (
	"errors"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

// With MySQL unreachable, the live-connection write fails before anything is sent,
// and says so: the caller may write the row again without counting it twice.
func TestAccumulateHourlyUsageOnLiveConnWhenMySQLIsDown(t *testing.T) {
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr, cfg.DBName, cfg.Timeout = "tcp", "127.0.0.1:1", "none", time.Second
	gdb, err := gorm.Open(gormmysql.New(gormmysql.Config{DSN: cfg.FormatDSN(), SkipInitializeWithVersion: true}), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	d := &DB{db: gdb}
	err = d.AccumulateHourlyUsageOnLiveConn(model.HourlyUsageStat{Hour: time.Now().UTC().Truncate(time.Hour), Model: "web-search", RequestCount: 1})
	if !errors.Is(err, ErrHourlyUsageNotSent) {
		t.Errorf("err = %v, want it to wrap ErrHourlyUsageNotSent", err)
	}
}

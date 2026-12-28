//go:build integration

package integration_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// The live-connection write counts like AccumulateHourlyUsage, and an error from
// the upsert itself (here the server refuses it: no such table) is not marked as
// not sent, since the statement went out. It runs on the package's shared MySQL
// server, in a database of its own.
func TestAccumulateHourlyUsageOnLiveConn(t *testing.T) {
	dsn, err := mysql.ParseDSN(sharedDSN)
	if err != nil {
		t.Fatal(err)
	}
	dsn.DBName = "hourly_usage_live"
	// A fresh database each run: the shared server lives for the whole package.
	admin, err := sql.Open("mysql", sharedDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec("DROP DATABASE IF EXISTS " + dsn.DBName); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Database.DSN = dsn.FormatDSN()
	if err := db.EnsureDatabase(cfg.Database.DSN); err != nil {
		t.Fatal(err)
	}
	d, err := db.NewDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	hour := time.Now().UTC().Truncate(time.Hour)
	row := model.HourlyUsageStat{Hour: hour, Upstream: "self", Model: "web-search", Unit: "units", IsWhitelisted: true, ServiceType: "tool", RequestCount: 2, OutputCount: 3}

	err = d.AccumulateHourlyUsageOnLiveConn(row)
	var refused *mysql.MySQLError
	if err == nil || errors.Is(err, db.ErrHourlyUsageNotSent) || !errors.As(err, &refused) {
		t.Fatalf("without the table: err = %v, want the server's refusal, not marked as not sent", err)
	}

	if err := d.Migrate(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := d.AccumulateHourlyUsageOnLiveConn(row); err != nil {
			t.Fatal(err)
		}
	}
	sums, err := d.SumHourlyUsageByModel("self", hour, hour.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 1 || sums[0].RequestCount != 4 || sums[0].OutputCount != 6 {
		t.Errorf("rows = %+v, want one web-search row with 4 requests and 6 units", sums)
	}
}

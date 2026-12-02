package models

import (
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/flashcatcloud/ibex/src/server/config"
	"github.com/flashcatcloud/ibex/src/storage"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMarkDoneStatus(t *testing.T) {
	for _, tc := range []struct {
		name         string
		reported     string
		assigned     bool
		logsAffected int64
	}{
		{name: "late success", reported: "success", logsAffected: 1},
		{name: "late failure", reported: "failed", logsAffected: 1},
		{name: "duplicate timeout", reported: "timeout"},
		{name: "stale report during retry", reported: "success"},
		{name: "complete current assignment", reported: "success", assigned: true},
		{name: "time out current assignment", reported: "timeout", assigned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			db, err := gorm.Open(mysql.New(mysql.Config{Conn: conn, SkipInitializeWithVersion: true}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			if err != nil {
				t.Fatal(err)
			}
			oldDB, oldCenter := storage.DB, config.C.IsCenter
			storage.DB, config.C.IsCenter = db, true
			t.Cleanup(func() { storage.DB, config.C.IsCenter = oldDB, oldCenter })

			mock.ExpectBegin()
			mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `task_host_42` WHERE id=? and host=? FOR UPDATE")).
				WithArgs(int64(42), "host").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(42))
			claim := mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `task_host_doing` WHERE id=? and host=? and clock=?")).
				WithArgs(int64(42), "host", int64(100))
			if tc.assigned {
				claim.WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectExec(regexp.QuoteMeta("UPDATE `task_host_42` SET `status`=?,`stderr`=?,`stdout`=? WHERE id=? and host=?")).
					WithArgs(tc.reported, "err", "out", int64(42), "host").WillReturnResult(sqlmock.NewResult(0, 1))
			} else {
				claim.WillReturnResult(sqlmock.NewResult(0, 0))
				if tc.reported != "timeout" {
					mock.ExpectExec(regexp.QuoteMeta("UPDATE `task_host_42` SET `stderr`=?,`stdout`=? WHERE (id=? and host=?) AND status=?")).
						WithArgs("err", "out", int64(42), "host", "timeout").WillReturnResult(sqlmock.NewResult(0, tc.logsAffected))
				}
			}
			mock.ExpectCommit()

			if err := MarkDoneStatus(42, 100, "host", tc.reported, "out", "err"); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

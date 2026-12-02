package models

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flashcatcloud/ibex/src/pkg/poster"
	"github.com/flashcatcloud/ibex/src/server/config"
	"github.com/flashcatcloud/ibex/src/storage"

	"github.com/toolkits/pkg/logger"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type TaskHost struct {
	II     int64  `gorm:"column:ii;primaryKey;autoIncrement" json:"-"`
	Id     int64  `gorm:"column:id;uniqueIndex:idx_id_host;not null" json:"id"`
	Host   string `gorm:"column:host;uniqueIndex:idx_id_host;size:128;not null" json:"host"`
	Status string `gorm:"column:status;size:32;not null" json:"status"`
	Stdout string `gorm:"column:stdout;type:text" json:"stdout"`
	Stderr string `gorm:"column:stderr;type:text" json:"stderr"`
}

func (taskHost *TaskHost) Upsert() error {
	db := DB()

	// 达梦的 gorm dialector 只在主键列全部出现在插入列里时才把 OnConflict 翻译成
	// MERGE INTO。TaskHost 的主键是自增的 ii，插入时为零值会被 gorm 省略，于是退化成
	// 裸 INSERT 撞上 (id, host) 唯一索引。边缘机房的告警自愈任务正是靠这个方法回写
	// 执行结果，撞了就写不回去。
	if db.Dialector.Name() == "dm" {
		return taskHost.upsertCompat(db)
	}

	return db.Table(tht(taskHost.Id)).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}, {Name: "host"}},
		DoUpdates: clause.AssignmentColumns([]string{"status", "stdout", "stderr"}),
	}).Create(taskHost).Error
}

// upsertCompat 先查后写。并发下两个调用可能都查到"不存在"，所以插入撞唯一键时退回更新。
func (taskHost *TaskHost) upsertCompat(db *gorm.DB) error {
	tbl := tht(taskHost.Id)

	update := func() error {
		return db.Table(tbl).Where("id = ? and host = ?", taskHost.Id, taskHost.Host).
			Updates(map[string]interface{}{
				"status": taskHost.Status,
				"stdout": taskHost.Stdout,
				"stderr": taskHost.Stderr,
			}).Error
	}

	var cnt int64
	if err := db.Table(tbl).Where("id = ? and host = ?", taskHost.Id, taskHost.Host).
		Count(&cnt).Error; err != nil {
		return err
	}
	if cnt > 0 {
		return update()
	}

	if err := db.Table(tbl).Create(taskHost).Error; err != nil {
		if isDuplicatedKey(err) {
			return update()
		}
		return err
	}
	return nil
}

// isDuplicatedKey 判断唯一键冲突。各方言的报错文本不同，只能按串匹配。
func isDuplicatedKey(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Duplicate entry") || // MySQL 1062
		strings.Contains(msg, "duplicate key value") || // PostgreSQL 23505
		strings.Contains(msg, "UNIQUE constraint failed") || // SQLite
		strings.Contains(msg, "-6602") // 达梦：违反唯一性约束
}

func (taskHost *TaskHost) Create() error {
	if config.C.IsCenter {
		return DB().Table(tht(taskHost.Id)).Create(taskHost).Error
	}
	return poster.PostByUrls(config.C.CenterApi, "/ibex/v1/task/host", taskHost)
}

func TaskHostUpserts(lst []TaskHost) (map[string]error, error) {
	if len(lst) == 0 {
		return nil, fmt.Errorf("empty list")
	}

	if !config.C.IsCenter {
		return poster.PostByUrlsWithResp[map[string]error](config.C.CenterApi, "/ibex/v1/task/hosts/upsert", lst)
	}

	errs := make(map[string]error, 0)
	for _, taskHost := range lst {
		if err := taskHost.Upsert(); err != nil {
			errs[fmt.Sprintf("%d:%s", taskHost.Id, taskHost.Host)] = err
		}
	}
	return errs, nil
}

func TaskHostGet(id int64, host string) (*TaskHost, error) {
	var ret []*TaskHost
	err := DB().Table(tht(id)).Where("id=? and host=?", id, host).Find(&ret).Error
	if err != nil {
		return nil, err
	}

	if len(ret) == 0 {
		return nil, nil
	}

	return ret[0], nil
}

func MarkDoneStatus(id, clock int64, host, status, stdout, stderr string, edgeAlertTriggered ...bool) error {
	if len(edgeAlertTriggered) > 0 && edgeAlertTriggered[0] {
		return CacheMarkDone(context.Background(), TaskHost{
			Id:     id,
			Host:   host,
			Status: status,
			Stdout: stdout,
			Stderr: stderr,
		})
	}

	if !config.C.IsCenter {
		return poster.PostByUrls(config.C.CenterApi, "/ibex/v1/mark/done", map[string]interface{}{
			"id":     id,
			"clock":  clock,
			"host":   host,
			"status": status,
			"stdout": stdout,
			"stderr": stderr,
		})
	}

	return DB().Transaction(func(tx *gorm.DB) error {
		// Match the lock order in RunWaitingHosts. SQLite serializes writes and
		// needs the first statement to be a write to avoid a read-to-write upgrade.
		if tx.Dialector.Name() != "sqlite" {
			if err := tx.Table(tht(id)).Where("id=? and host=?", id, host).
				Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Find(&TaskHost{}).Error; err != nil {
				return err
			}
		}

		assignment := tx.Where("id=? and host=? and clock=?", id, host, clock).Delete(&TaskHostDoing{})
		if assignment.Error != nil {
			return assignment.Error
		}

		result := tx.Table(tht(id)).Where("id=? and host=?", id, host)
		updates := map[string]interface{}{"stdout": stdout, "stderr": stderr}
		if assignment.RowsAffected > 0 {
			updates["status"] = status
			return result.Updates(updates).Error
		}
		if status == "timeout" {
			// A repeated timeout scan must not erase logs from a late report.
			return nil
		}
		return result.Where("status=?", "timeout").Updates(updates).Error
	})
}

func RealTimeUpdateOutput(id int64, host, stdout, stderr string) error {
	return DB().Transaction(func(tx *gorm.DB) error {
		err := tx.Table(tht(id)).Where("id=? and host=?", id, host).Updates(map[string]interface{}{
			"stdout": stdout,
			"stderr": stderr,
		}).Error
		if err != nil {
			return err
		}

		return nil
	})
}

func CacheMarkDone(ctx context.Context, taskHost TaskHost) error {
	if err := storage.Cache.HDel(ctx, IBEX_HOST_DOING, hostDoingCacheKey(taskHost.Id, taskHost.Host)).Err(); err != nil {
		return err
	}
	TaskHostCachePush(taskHost)

	return nil
}

func WaitingHostList(id int64, limit ...int) ([]TaskHost, error) {
	var hosts []TaskHost
	session := DB().Table(tht(id)).Where("id = ? and status = 'waiting'", id).Order("ii")
	if len(limit) > 0 {
		session = session.Limit(limit[0])
	}
	err := session.Find(&hosts).Error
	return hosts, err
}

func WaitingHostCount(id int64) (int64, error) {
	return TableRecordCount(tht(id), "id=? and status='waiting'", id)
}

func UnexpectedHostCount(id int64) (int64, error) {
	return TableRecordCount(tht(id), "id=? and status in ('failed', 'timeout', 'killfailed')", id)
}

func IngStatusHostCount(id int64) (int64, error) {
	return TableRecordCount(tht(id), "id=? and status in ('waiting', 'running', 'killing')", id)
}

func RunWaitingHosts(taskHosts []TaskHost) error {
	count := len(taskHosts)
	if count == 0 {
		return nil
	}

	now := time.Now().Unix()

	return DB().Transaction(func(tx *gorm.DB) error {
		for i := 0; i < count; i++ {
			if err := tx.Table(tht(taskHosts[i].Id)).Where("id=? and host=?", taskHosts[i].Id, taskHosts[i].Host).Update("status", "running").Error; err != nil {
				return err
			}
			err := tx.Create(&TaskHostDoing{Id: taskHosts[i].Id, Host: taskHosts[i].Host, Clock: now, Action: "start"}).Error
			if err != nil {
				return err
			}
		}

		return nil
	})
}

func TaskHostStatus(id int64) ([]TaskHost, error) {
	var ret []TaskHost
	err := DB().Table(tht(id)).Select("id", "host", "status").Where("id=?", id).Order("ii").Find(&ret).Error
	return ret, err
}

func TaskHostGets(id int64) ([]TaskHost, error) {
	var ret []TaskHost
	err := DB().Table(tht(id)).Where("id=?", id).Order("ii").Find(&ret).Error
	return ret, err
}

var (
	taskHostCache = make([]TaskHost, 0, 128)
	taskHostLock  sync.RWMutex
)

func TaskHostCachePush(taskHost TaskHost) {
	taskHostLock.Lock()
	defer taskHostLock.Unlock()

	taskHostCache = append(taskHostCache, taskHost)
}

func TaskHostCachePopAll() []TaskHost {
	taskHostLock.Lock()
	defer taskHostLock.Unlock()

	all := taskHostCache
	taskHostCache = make([]TaskHost, 0, 128)

	return all
}

func ReportCacheResult() error {
	result := TaskHostCachePopAll()
	reports := make([]TaskHost, 0)
	for _, th := range result {
		// id大于redis初始id，说明是edge与center失联时，本地告警规则触发的自愈脚本生成的id
		// 为了防止不同边缘机房生成的脚本任务id相同，不上报结果至数据库
		if th.Id >= storage.IDINITIAL {
			logger.Infof("task[%d] host[%s] done, result:[%v]", th.Id, th.Host, th)
		} else {
			reports = append(reports, th)
		}
	}

	if len(reports) == 0 {
		return nil
	}

	errs, err := TaskHostUpserts(reports)
	if err != nil {
		return err
	}
	for key, err := range errs {
		logger.Warningf("report task_host_cache[%s] result error: %v", key, err)
	}
	return nil
}

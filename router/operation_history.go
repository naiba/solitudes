package router

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

var processID = uuid.NewString()
var historyWriter sync.Mutex
var savedDays = make(map[string]runtimeCounters)

func saveOperationHistory(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := flushHistory(solitudes.System.DB.WithContext(ctx), time.Now().UTC()); err != nil {
		log.Printf("operation history: %T", err)
	}
}

func flushHistory(db *gorm.DB, now time.Time) error {
	historyWriter.Lock()
	defer historyWriter.Unlock()
	oldest := now.UTC().AddDate(0, 0, -29).Format(time.DateOnly)
	operations.Lock()
	rows := make([]model.OperationDay, 0, len(operations.days))
	for day, c := range operations.days {
		if day >= oldest && savedDays[day] != *c {
			rows = append(rows, model.OperationDay{Day: day, Instance: processID, OperationCounts: model.OperationCounts(*c)})
		}
	}
	operations.Unlock()
	if len(rows) > 0 {
		if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&rows).Error; err != nil {
			return err
		}
	}
	// Retain the live totals across midnight so a dashboard can safely
	// replace this process's database rows without racing the writer.
	operations.Lock()
	for _, row := range rows {
		savedDays[row.Day] = runtimeCounters(row.OperationCounts)
	}
	for day := range operations.days {
		if day < oldest {
			delete(operations.days, day)
			delete(savedDays, day)
		}
	}
	operations.Unlock()
	return db.Where("day < ?", oldest).Delete(&model.OperationDay{}).Error
}

type operationTrend struct {
	Day                                                            string
	Sent, SendErrors, Received, ReceiveErrors, Logins, LoginErrors int64
	SendRate, ReceiveRate                                          string
}

func percentage(n, total int64) string {
	if total == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(total))
}

func (h *runtimeHealth) readHistory(db *gorm.DB, now time.Time) error {
	var rows []model.OperationDay
	if err := db.Where("day >= ?", now.AddDate(0, 0, -29).Format(time.DateOnly)).Find(&rows).Error; err != nil {
		return err
	}
	// Include the current minute once even if it hasn't reached disk yet.
	operations.Lock()
	for day, c := range operations.days {
		rows = append(rows, model.OperationDay{Day: day, OperationCounts: model.OperationCounts(*c)})
	}
	operations.Unlock()
	days := map[string]operationTrend{}
	var sent, inbound int64
	for _, r := range rows {
		if r.Instance == processID {
			continue
		}
		day := days[r.Day]
		day.Sent += r.Delivered
		day.SendErrors += r.Deferred + r.Rejected
		day.Received += r.Verified
		day.ReceiveErrors += r.BadSignature + r.Malformed + r.KeyUnavailable
		day.Logins += r.IdentityVerified
		day.LoginErrors += r.ProviderUnavailable + r.IdentityRejected
		days[r.Day] = day
		sent = max(sent, r.LastDelivered)
		inbound = max(inbound, r.LastVerified)
	}

	h.LastSent = observationTime(sent)
	h.LastInbound = observationTime(inbound)
	for i := 0; i < 7; i++ {
		date := now.AddDate(0, 0, -i).Format(time.DateOnly)
		day := days[date]
		day.Day = date
		day.SendRate = percentage(day.Sent, day.Sent+day.SendErrors)
		day.ReceiveRate = percentage(day.Received, day.Received+day.ReceiveErrors)
		h.History = append(h.History, day)
	}
	return nil
}

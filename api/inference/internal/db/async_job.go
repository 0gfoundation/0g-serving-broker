package db

import (
	"time"

	"github.com/0glabs/0g-serving-broker/inference/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CreateAsyncJob creates a new async job record.
func (d *DB) CreateAsyncJob(job model.AsyncJob) error {
	return d.db.Create(&job).Error
}

// CreateAsyncJobWithBilling atomically creates an async job and its billing request
// in a single transaction. If either insert fails, both are rolled back — preventing
// orphaned billing records that would need manual cleanup.
func (d *DB) CreateAsyncJobWithBilling(job model.AsyncJob, req model.Request) error {
	req = d.pendingRequest(req)
	return d.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&req).Error; err != nil {
			return err
		}
		if err := tx.Create(&job).Error; err != nil {
			return err
		}
		return nil
	})
}

// GetAsyncJob retrieves an async job by its job ID.
func (d *DB) GetAsyncJob(jobID string) (model.AsyncJob, error) {
	var job model.AsyncJob
	err := d.db.Where("job_id = ?", jobID).First(&job).Error
	return job, err
}

// UpdateAsyncJobStatus updates the status, response body, response headers, and error message of a job.
func (d *DB) UpdateAsyncJobStatus(jobID string, status model.AsyncJobStatus, responseBody []byte, responseHeaders []byte, errorMessage string) error {
	updates := map[string]interface{}{
		"status": string(status),
	}
	if errorMessage != "" {
		updates["error_message"] = errorMessage
	}
	if responseBody != nil {
		updates["response_body"] = responseBody
	}
	if responseHeaders != nil {
		updates["response_headers"] = responseHeaders
	}
	q := d.db.Model(&model.AsyncJob{}).Where("job_id = ?", jobID)
	if !d.routedImages {
		return q.Updates(updates).Error
	}
	switch status {
	case model.AsyncJobStatusProcessing:
		q = q.Where("status = ?", model.AsyncJobStatusPending)
		updates["expires_at"] = nil
	case model.AsyncJobStatusCompleted:
		q = q.Where("status = ?", model.AsyncJobStatusProcessing)
		updates["expires_at"] = time.Now().Add(d.resultTTL)
	case model.AsyncJobStatusFailed:
		q = q.Where("status IN ?", []model.AsyncJobStatus{model.AsyncJobStatusPending, model.AsyncJobStatusProcessing})
		updates["expires_at"] = time.Now().Add(d.resultTTL)
	}
	result := q.Updates(updates)
	if result.Error == nil && result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// StoreSealedAsyncResult writes a sealed job's result (the frame with its
// ciphertext emptied, and the ciphertext). Called before the job is marked
// completed: the poll serves the frame only for a completed job, so the status
// flip remains the commit point and a failure in between leaves nothing served.
func (d *DB) StoreSealedAsyncResult(jobID string, frame, ciphertext []byte) error {
	return d.db.Model(&model.AsyncJob{}).
		Where("job_id = ?", jobID).
		Updates(map[string]interface{}{
			"sealed_frame":  frame,
			"sealed_result": ciphertext,
		}).Error
}

// MarkProcessingAsyncJobsAsFailed marks all pending and processing jobs as failed.
// This is used on startup to recover from broker crashes. Both statuses must be
// covered because pending jobs lived in the in-memory channel queue which is lost
// on restart — they will never be picked up by a worker.
func (d *DB) MarkProcessingAsyncJobsAsFailed() error {
	if d.routedImages {
		return d.db.Model(&model.AsyncJob{}).Where("status IN ?", []model.AsyncJobStatus{model.AsyncJobStatusPending, model.AsyncJobStatusProcessing}).
			Updates(map[string]any{"status": model.AsyncJobStatusFailed, "error_message": "broker restarted", "expires_at": time.Now().Add(d.resultTTL)}).Error
	}
	return d.db.Model(&model.AsyncJob{}).
		Where("status IN ?", []string{
			string(model.AsyncJobStatusPending),
			string(model.AsyncJobStatusProcessing),
		}).
		Updates(map[string]interface{}{
			"status":        string(model.AsyncJobStatusFailed),
			"error_message": "broker restarted",
		}).Error
}

// UpdateAsyncJobExpiry updates the expiration time of a job.
func (d *DB) UpdateAsyncJobExpiry(jobID string, expiresAt *time.Time) error {
	return d.db.Model(&model.AsyncJob{}).
		Where("job_id = ?", jobID).
		Update("expires_at", expiresAt).Error
}

// CompleteAsyncJobWithBilling atomically stores the job result and updates billing fees
// in a single database transaction. If either operation fails, both are rolled back —
// ensuring the user is never billed for a result they cannot retrieve.
//
// Retries up to 3 times with backoff for transient DB errors (connection blips, deadlocks),
// since by this point the expensive provider work is already done.
func (d *DB) CompleteAsyncJobWithBilling(
	jobID string,
	responseBody []byte,
	responseHeaders []byte,
	expiresAt *time.Time,
	requestHash string,
	outputFee string,
	totalFee string,
	outputCount int64,
) error {
	return withRetry(3, func() error {
		return d.db.Transaction(func(tx *gorm.DB) error {
			// Missing rows must roll back both writes. A retry after an
			// ambiguous commit can legitimately change zero rows in MySQL.
			if d.routedImages {
				var job model.AsyncJob
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("status", "request_hash").Where("job_id = ?", jobID).Take(&job).Error; err != nil {
					return err
				}
				if job.RequestHash != requestHash {
					return gorm.ErrRecordNotFound
				}
				if job.Status == model.AsyncJobStatusCompleted {
					return nil
				}
				if job.Status != model.AsyncJobStatusProcessing {
					return gorm.ErrRecordNotFound
				}
			}
			result := tx.Model(&model.AsyncJob{}).
				Where("job_id = ?", jobID).
				Updates(map[string]interface{}{
					"status":           string(model.AsyncJobStatusCompleted),
					"response_body":    responseBody,
					"response_headers": responseHeaders,
					"error_message":    "",
					"expires_at":       expiresAt,
				})
			if result.Error != nil {
				return result.Error
			}
			if d.routedImages && result.RowsAffected != 1 {
				return gorm.ErrRecordNotFound
			}

			result = tx.Model(&model.Request{}).
				Where("request_hash = ?", requestHash).
				Updates(map[string]interface{}{
					"output_fee":   outputFee,
					"fee":          totalFee,
					"output_count": outputCount,
				})
			if result.Error != nil {
				return result.Error
			}
			if d.routedImages && result.RowsAffected != 1 {
				return gorm.ErrRecordNotFound
			}

			return nil
		})
	})
}

// withRetry retries fn up to maxAttempts times with incremental backoff.
// Safe for idempotent operations like database transactions.
func withRetry(maxAttempts int, fn func() error) error {
	var err error
	for i := 0; i < maxAttempts; i++ {
		if err = fn(); err == nil {
			return nil
		}
		if i < maxAttempts-1 {
			time.Sleep(time.Duration(i+1) * 500 * time.Millisecond)
		}
	}
	return err
}

// DeleteExpiredAsyncJobs deletes jobs whose expiry time has passed.
// Includes pending jobs as a safety net: if startup recovery misses orphaned
// pending jobs (e.g., due to a bug), the TTL cleanup will catch them.
func (d *DB) DeleteExpiredAsyncJobs() error {
	now := time.Now()
	if d.routedImages {
		// Pending jobs are owned by the live queue. Startup recovery handles orphans.
		return d.db.Where("expires_at <= ? AND status IN ?", now, []model.AsyncJobStatus{model.AsyncJobStatusCompleted, model.AsyncJobStatusFailed}).Delete(&model.AsyncJob{}).Error
	}
	return d.db.
		Where("expires_at IS NOT NULL AND expires_at <= ?", now).
		Where("status IN ?", []string{
			string(model.AsyncJobStatusPending),
			string(model.AsyncJobStatusCompleted),
			string(model.AsyncJobStatusFailed),
		}).
		Delete(&model.AsyncJob{}).Error
}

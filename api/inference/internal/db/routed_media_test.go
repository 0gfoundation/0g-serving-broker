//go:build integration

package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

func TestRoutedMediaSettlement(t *testing.T) {
	d := setupTestDB(t)
	migrateVideoPollTables(t, d)
	require.NoError(t, d.db.AutoMigrate(&model.AsyncJob{}, &model.VideoJobOwner{}, &model.User{}, &model.DailyStat{}, &model.HourlyUsageStat{}))
	d.routedImages = true
	req := func(id string) model.Request {
		return model.Request{RequestHash: id, Nonce: id, UserAddress: "owner", ServiceName: "image-editing", ModelName: "image", Upstream: "alpha", Unit: "images", InputFee: "0", Fee: "0", OutputCount: 4}
	}
	// Freeze both workers before delivery and run Event's real selection and
	// deletion between admission and completion for the same wallet.
	require.NoError(t, d.CreateRequest(req("ready")))
	require.NoError(t, d.UpdateRequestFeesAndCount("ready", "3", "3", 1))
	require.NoError(t, d.CreateRequest(req("sync")))
	job := model.AsyncJob{JobID: "job", RequestHash: "async", Status: model.AsyncJobStatusProcessing, OutputCount: 4, UserAddress: "owner", ServiceType: "image-editing"}
	require.NoError(t, d.CreateAsyncJobWithBilling(job, req("async")))
	backdateRequestCreatedAt(t, d, "async", time.Now().Add(-26*time.Hour))
	require.NoError(t, d.PruneRequest(time.Hour))
	opts := model.RequestListOptions{ExcludeZeroOutput: true}
	rows, _, err := d.ListRequest(opts)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "ready", rows[0].RequestHash)
	require.NoError(t, d.AccumulateAndDeleteRequests([]*model.Request{&rows[0]}, AccumulateOptions{ServiceType: "image-editing"}))
	for _, id := range []string{"sync", "async"} {
		r, err := d.GetRequest(id)
		require.NoError(t, err)
		require.Zero(t, r.OutputCount)
	}
	require.NoError(t, d.UpdateRequestFeesAndCount("sync", "3", "3", 1))
	expires := time.Now().Add(time.Hour)
	require.NoError(t, d.CompleteAsyncJobWithBilling("job", []byte("{}"), nil, &expires, "async", "6", "6", 2))
	rows, fee, err := d.ListRequest(opts)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "9", fee.String())
	require.ErrorIs(t, d.UpdateRequestFeesAndCount("missing", "3", "3", 1), gorm.ErrRecordNotFound)
	job.JobID, job.RequestHash = "missing", "missing"
	require.NoError(t, d.CreateAsyncJob(job))
	require.ErrorIs(t, d.CompleteAsyncJobWithBilling("missing", []byte("{}"), nil, &expires, "missing", "6", "6", 2), gorm.ErrRecordNotFound)
	stillPending, err := d.GetAsyncJob("missing")
	require.NoError(t, err)
	require.Equal(t, model.AsyncJobStatusProcessing, stillPending.Status)

	d.routedImages = false
	d.routedVideo = true
	seedVideoRequest(t, d, "video")
	now := time.Now()
	backdateRequestCreatedAt(t, d, "video", now.Add(-65*time.Minute))
	require.NoError(t, d.PruneRequest(time.Hour))
	video := newVideoPollJob("video", model.VideoPollStatusPending, now, now.Add(55*time.Minute))
	video.ChatKey, video.Upstream = "key", "alpha"
	missing := video
	missing.RequestHash = "absent"
	require.ErrorIs(t, d.RegisterVideoJob(missing, "0xUser", "0"), ErrVideoPollJobRequestMissing)
	require.NoError(t, d.RegisterVideoJob(video, "0xUser", "7"))
	r, err := d.GetRequest("video")
	require.NoError(t, err)
	require.Equal(t, "7", r.Fee)

	// Unrouted databases retain the previous insert and prune behavior.
	d.routedVideo = false
	require.NoError(t, d.CreateRequest(req("legacy")))
	r, err = d.GetRequest("legacy")
	require.NoError(t, err)
	require.EqualValues(t, 4, r.OutputCount)
	seedVideoRequest(t, d, "legacy-old")
	backdateRequestCreatedAt(t, d, "legacy-old", now.Add(-65*time.Minute))
	require.NoError(t, d.PruneRequest(time.Hour))
	_, err = d.GetRequest("legacy-old")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestRoutedImageQueue(t *testing.T) {
	d := setupTestDB(t)
	require.NoError(t, d.db.AutoMigrate(&model.AsyncJob{}))
	d.routedImages = true
	d.resultTTL = time.Hour
	expired := time.Now().Add(-time.Hour)
	const id = "waiting"
	require.NoError(t, d.CreateAsyncJob(model.AsyncJob{JobID: id, Status: model.AsyncJobStatusPending, ExpiresAt: &expired}))
	require.NoError(t, d.DeleteExpiredAsyncJobs())
	update := func(job string, status model.AsyncJobStatus) error {
		return d.UpdateAsyncJobStatus(job, status, nil, nil, "")
	}
	require.ErrorIs(t, update("missing", model.AsyncJobStatusProcessing), gorm.ErrRecordNotFound)
	require.NoError(t, update(id, model.AsyncJobStatusProcessing))
	require.ErrorIs(t, update(id, model.AsyncJobStatusProcessing), gorm.ErrRecordNotFound)
	require.NoError(t, update(id, model.AsyncJobStatusCompleted))
	require.ErrorIs(t, update(id, model.AsyncJobStatusFailed), gorm.ErrRecordNotFound)
	job, err := d.GetAsyncJob(id)
	require.NoError(t, err)
	require.True(t, job.ExpiresAt.After(time.Now()))
	require.Equal(t, model.AsyncJobStatusCompleted, job.Status)
}

func TestRoutedImageHold(t *testing.T) {
	d := setupTestDB(t)
	migrateVideoPollTables(t, d)
	require.NoError(t, d.db.AutoMigrate(&model.AsyncJob{}, &model.User{}))
	d.routedImages = true
	req := func(id string) model.Request {
		return model.Request{RequestHash: id, Nonce: id, UserAddress: "owner", ServiceName: "text-to-image", Unit: "images", InputFee: "0", Fee: "30", OutputCount: 3}
	}
	total := func(want string) {
		fee, err := d.CalculateUnsettledFee("owner")
		require.NoError(t, err)
		require.Equal(t, want, fee.String())
	}
	require.NoError(t, d.CreateRequest(req("sync")))
	job := model.AsyncJob{JobID: "image", RequestHash: "async", Status: model.AsyncJobStatusProcessing, OutputCount: 3, UserAddress: "owner", ServiceType: "text-to-image"}
	require.NoError(t, d.CreateAsyncJobWithBilling(job, req("async")))
	total("60")
	rows, _, err := d.ListRequest(model.RequestListOptions{ExcludeZeroOutput: true})
	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, d.ReleaseImageReserve("sync"))
	total("30")
	exp := time.Now().Add(time.Hour)
	require.NoError(t, d.CompleteAsyncJobWithBilling("image", []byte("{}"), nil, &exp, "async", "10", "10", 1))
	require.NoError(t, d.ReleaseImageReserve("async"))
	total("10")
	require.NoError(t, d.CreateRequest(req("crash")))
	total("40")
	require.NoError(t, d.ReleaseAbandonedImageReserves())
	total("10")
}

func TestRoutedVideoAdmissionHold(t *testing.T) {
	d := setupTestDB(t)
	migrateVideoPollTables(t, d)
	require.NoError(t, d.db.AutoMigrate(&model.VideoJobOwner{}))
	d.routedVideo = true
	now := time.Now()
	for _, hash := range []string{"failed", "accepted"} {
		req := model.Request{UserAddress: "0xUser", ServiceName: "video-generation", Fee: "200", InputFee: "0", Nonce: hash, RequestHash: hash}
		require.NoError(t, d.CreateRequest(req))
		fee, err := d.CalculateUnsettledFee("0xUser")
		require.NoError(t, err)
		require.Equal(t, "200", fee.String())
		if hash == "accepted" {
			job := newVideoPollJob(hash, model.VideoPollStatusPending, now, now.Add(time.Hour))
			job.Upstream = "beta"
			job.ChatKey = "proof"
			require.NoError(t, d.RegisterVideoJob(job, "0xUser", "200"))
			require.NoError(t, d.RegisterVideoJob(job, "0xUser", "200"))
		}
		require.NoError(t, d.ReleaseUnregisteredVideo(hash))
		got, err := d.GetRequest(hash)
		require.NoError(t, err)
		if hash == "accepted" {
			require.Equal(t, "200", got.Fee)
		} else {
			require.Equal(t, "0", got.Fee)
		}
	}
}

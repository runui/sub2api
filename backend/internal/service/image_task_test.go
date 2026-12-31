package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type imageTaskMemoryStore struct {
	task    *ImageTaskRecord
	ttl     time.Duration
	saveErr error
	getErr  error
}

func (s *imageTaskMemoryStore) Save(_ context.Context, task *ImageTaskRecord, ttl time.Duration) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	copy := *task
	s.task = &copy
	s.ttl = ttl
	return nil
}

func (s *imageTaskMemoryStore) CompareAndSwap(ctx context.Context, before, after *ImageTaskRecord, ttl time.Duration) (bool, error) {
	if !reflect.DeepEqual(s.task, before) {
		return false, nil
	}
	if ttl == 0 {
		ttl = s.ttl
	}
	err := s.Save(ctx, after, ttl)
	return err == nil, err
}

func (s *imageTaskMemoryStore) Get(_ context.Context, _ string) (*ImageTaskRecord, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if s.task == nil {
		return nil, ErrImageTaskNotFound
	}
	copy := *s.task
	return &copy, nil
}

func TestImageTaskServiceLifecycleAndOwnership(t *testing.T) {
	store := &imageTaskMemoryStore{}
	svc := NewImageTaskServiceWithOptions(store, time.Hour, 10*time.Minute)
	owner := ImageTaskOwner{UserID: 7, APIKeyID: 9}

	created, err := svc.Create(context.Background(), owner)
	require.NoError(t, err)
	require.Equal(t, ImageTaskStatusProcessing, created.Status)
	require.Equal(t, created.ID, created.TaskID)
	require.Equal(t, "image.generation.task", created.Object)
	require.Equal(t, time.Hour, store.ttl)
	require.Equal(t, owner.UserID, store.task.UserID)
	require.Equal(t, owner.APIKeyID, store.task.APIKeyID)

	_, err = svc.Get(context.Background(), ImageTaskOwner{UserID: 7, APIKeyID: 10}, created.ID)
	require.ErrorIs(t, err, ErrImageTaskNotFound)

	result := json.RawMessage(`{"created":123,"data":[{"url":"https://example.test/image.png"}]}`)
	require.NoError(t, svc.Complete(context.Background(), created.ID, http.StatusOK, result))

	completed, err := svc.Get(context.Background(), owner, created.ID)
	require.NoError(t, err)
	require.Equal(t, ImageTaskStatusCompleted, completed.Status)
	require.Equal(t, http.StatusOK, completed.HTTPStatus)
	require.Equal(t, "https://example.test/image.png", completed.ImageURL)
	require.JSONEq(t, string(result), string(completed.Result))
	require.NotNil(t, completed.CompletedAt)
}

func TestImageTaskServiceMediaLinkSurvivesTimeoutAndUploadFailure(t *testing.T) {
	ctx := context.Background()
	owner := ImageTaskOwner{UserID: 7, APIKeyID: 9}
	for _, timeout := range []bool{true, false} {
		store := &imageTaskMemoryStore{}
		svc := NewImageTaskServiceWithResolver(store, func() (*ImageResultUploader, bool) { return nil, false }, time.Hour, time.Minute)
		created, err := svc.Create(ctx, owner)
		require.NoError(t, err)
		require.NoError(t, svc.LinkMediaRequest(ctx, created.ID, "durable-job"))
		require.NoError(t, svc.LinkMediaRequest(ctx, created.ID, "durable-job"))
		require.ErrorIs(t, svc.LinkMediaRequest(ctx, created.ID, "other-job"), ErrImageTaskUnavailable)
		require.Equal(t, time.Hour, store.ttl)
		current, err := svc.Get(ctx, owner, created.ID)
		require.NoError(t, err)
		require.Equal(t, "durable-job", current.MediaRequestID)
		require.Equal(t, ImageTaskStatusProcessing, current.Status)
		_, err = svc.Get(ctx, ImageTaskOwner{UserID: 7, APIKeyID: 8}, created.ID)
		require.ErrorIs(t, err, ErrImageTaskNotFound)
		if timeout {
			store.task.ExecutionUntil = time.Now().Add(-time.Second).UnixMilli()
		} else {
			require.NoError(t, svc.Complete(ctx, created.ID, http.StatusOK, json.RawMessage(`{"data":[{"url":"https://fal.media/a.png"}]}`)))
		}
		failed, err := svc.Get(ctx, owner, created.ID)
		require.NoError(t, err)
		require.Equal(t, ImageTaskStatusFailed, failed.Status)
		require.Equal(t, "durable-job", failed.MediaRequestID)
		require.Empty(t, failed.Result)
		require.ErrorIs(t, svc.LinkMediaRequest(ctx, created.ID, "late-job"), ErrImageTaskUnavailable)
	}
}

type competingImageLinkStore struct {
	imageTaskMemoryStore
	winner string
}

func (s *competingImageLinkStore) CompareAndSwap(ctx context.Context, before, after *ImageTaskRecord, ttl time.Duration) (bool, error) {
	// Simulate another writer updating the Redis record between Get and CAS.
	s.task.MediaRequestID = s.winner
	return s.imageTaskMemoryStore.CompareAndSwap(ctx, before, after, ttl)
}

func TestImageTaskServiceMediaLinkCAS(t *testing.T) {
	ctx := context.Background()
	for _, winner := range []string{"same", "different"} {
		store := &competingImageLinkStore{winner: winner}
		svc := NewImageTaskService(store)
		created, err := svc.Create(ctx, ImageTaskOwner{UserID: 1, APIKeyID: 2})
		require.NoError(t, err)
		err = svc.LinkMediaRequest(ctx, created.ID, "same")
		if winner == "same" {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, ErrImageTaskUnavailable)
		}
		require.Equal(t, winner, store.task.MediaRequestID)
	}
}

func TestImageTaskServiceConfiguredResultTTLIsUsedForTerminalRetention(t *testing.T) {
	store := &imageTaskMemoryStore{}
	processingTTL := 2 * time.Hour
	resultTTL := 7 * time.Minute
	svc := NewImageTaskServiceWithResultTTL(store, processingTTL, 10*time.Minute, resultTTL)
	created, err := svc.Create(context.Background(), ImageTaskOwner{UserID: 1, APIKeyID: 2})
	require.NoError(t, err)
	require.Equal(t, processingTTL, store.ttl)

	require.NoError(t, svc.Complete(context.Background(), created.ID, http.StatusOK, json.RawMessage(`{"data":[]}`)))
	require.Equal(t, resultTTL, store.ttl)
	require.InDelta(t, time.Now().Add(resultTTL).Unix(), store.task.ExpiresAt, 2)
}

func TestImageTaskServiceInvalidResultTTLFallsBackWithoutChangingExecutionTimeout(t *testing.T) {
	svc := NewImageTaskServiceWithResultTTL(&imageTaskMemoryStore{}, time.Hour, 10*time.Minute, 0)
	require.Equal(t, defaultImageTaskTTL, svc.resultTTL)
	require.Equal(t, 10*time.Minute, svc.ExecutionTimeout())

	svc = NewImageTaskServiceWithResultTTL(&imageTaskMemoryStore{}, time.Hour, 10*time.Minute, -time.Second)
	require.Equal(t, defaultImageTaskTTL, svc.resultTTL)
}

func TestImageTaskServiceInvalidResultBecomesFailed(t *testing.T) {
	store := &imageTaskMemoryStore{}
	svc := NewImageTaskServiceWithOptions(store, time.Hour, time.Minute)
	created, err := svc.Create(context.Background(), ImageTaskOwner{UserID: 1, APIKeyID: 2})
	require.NoError(t, err)

	require.NoError(t, svc.Complete(context.Background(), created.ID, http.StatusOK, json.RawMessage(`not-json`)))
	got, err := svc.Get(context.Background(), ImageTaskOwner{UserID: 1, APIKeyID: 2}, created.ID)
	require.NoError(t, err)
	require.Equal(t, ImageTaskStatusFailed, got.Status)
	require.Equal(t, http.StatusBadGateway, got.HTTPStatus)
	require.Contains(t, string(got.Error), "non-JSON")
}

func TestImageTaskServiceMapsStoreFailures(t *testing.T) {
	store := &imageTaskMemoryStore{saveErr: errors.New("redis down")}
	svc := NewImageTaskService(store)

	_, err := svc.Create(context.Background(), ImageTaskOwner{UserID: 1, APIKeyID: 2})
	require.ErrorIs(t, err, ErrImageTaskUnavailable)
}

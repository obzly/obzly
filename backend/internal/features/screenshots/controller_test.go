package screenshots

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/config"
	"obzly/internal/features/api_keys"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
	rate_limit "obzly/internal/util/rate_limit"
)

type fixture struct {
	router  *gin.Engine
	service *Service
	project uuid.UUID
	owner   string
	key     string
	now     time.Time
}

func Test_Screenshot_UploadedWithAProjectKey_ReadOnlyByProjectMembers(t *testing.T) {
	for name, bucket := range map[string]string{"local disk": "", "bucket": "file://" + t.TempDir() + "?metadata=skip"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, bucket)
			picture := testPicture(t)
			id := f.upload(t, f.key, picture, http.StatusOK)

			read := f.read(f.project, id, "Bearer "+f.owner)
			require.Equal(t, http.StatusOK, read.Code, read.Body)
			assert.Equal(t, picture, read.Body.Bytes())
			assert.Equal(t, "image/jpeg", read.Header().Get("Content-Type"))
			assert.Equal(t, "nosniff", read.Header().Get("X-Content-Type-Options"))

			outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)
			assert.Equal(t, http.StatusForbidden, f.read(f.project, id, "Bearer "+outsider.Token).Code)
			assert.Equal(t, http.StatusUnauthorized, f.read(f.project, id, "").Code)
			other := projects_testing.CreateTestProject("Other "+uuid.NewString()[:8],
				users_testing.CreateTestUser(users_enums.UserRoleAdmin), f.router)
			admin := users_testing.CreateTestUser(users_enums.UserRoleAdmin)
			assert.Equal(t, http.StatusNotFound, f.read(other.ID, id, "Bearer "+admin.Token).Code,
				"another project's path doesn't reach it")
			assert.Equal(t, http.StatusNotFound, f.read(f.project, uuid.NewString(), "Bearer "+f.owner).Code)
		})
	}
}

func Test_Screenshot_RefusesWhatIsntASmallJPEG_OrHasNoKey(t *testing.T) {
	f := newFixture(t, "")
	f.upload(t, "lb_unknown", testPicture(t), http.StatusUnauthorized)
	f.upload(t, f.key, []byte("<html><script>alert(1)</script></html>"), http.StatusBadRequest)
	f.upload(t, f.key, nil, http.StatusBadRequest)
	f.upload(t, f.key, append(testPicture(t), make([]byte, spec.MaxScreenshotBytes)...), http.StatusBadRequest)
}

func Test_Screenshot_UploadsBeyondTheRate_AreRefused(t *testing.T) {
	f := newFixture(t, "")
	picture := testPicture(t)
	refused := 0
	for range uploadBurst/uploadCost + 5 {
		if f.post(f.key, picture).Code == http.StatusTooManyRequests {
			refused++
		}
	}
	assert.Positive(t, refused)
}

func Test_Screenshot_PassedRunsUploads_LeaveFailuresTheirRate(t *testing.T) {
	f := newFixture(t, "")
	picture := testPicture(t)
	refused := 0
	for range uploadBurst/uploadCost + 5 {
		if f.postTo(report.ScreenshotPath+"?passed=true", f.key, picture).Code == http.StatusTooManyRequests {
			refused++
		}
	}
	require.Positive(t, refused)
	f.upload(t, f.key, picture, http.StatusOK)
}

func Test_Sweep_TooManyPassedPictures_NeverPushOutAFailures(t *testing.T) {
	f := newFixture(t, "")
	failure := f.upload(t, f.key, testPicture(t), http.StatusOK)
	answer := f.postTo(report.ScreenshotPath+"?passed=true", f.key, testPicture(t))
	require.Equal(t, http.StatusOK, answer.Code, answer.Body.String())
	db := storage.GetDb()
	require.NoError(t, db.Exec("UPDATE synthetic_screenshots SET created_at = ? WHERE id = ?",
		f.now.Add(-time.Hour), failure).Error)
	// Newer than both, and enough to fill the passed runs' share.
	require.NoError(t, db.Exec(`
		INSERT INTO synthetic_screenshots (id, project_id, path, in_bucket, size_bytes, created_at)
		SELECT gen_random_uuid(), ?, 'synthetic-screenshots/x/passed/2026-12-25/' || n || '.jpg', FALSE, 1, ?
		FROM generate_series(1, ?) AS n`, f.project, f.now.Add(time.Minute), maxPerProject).Error)

	require.NoError(t, f.service.sweep(context.Background()))

	var passed, failed int64
	require.NoError(t, db.Model(&screenshot{}).Where("project_id = ? AND path LIKE '%/passed/%'", f.project).Count(&passed).Error)
	require.NoError(t, db.Model(&screenshot{}).Where("project_id = ? AND path NOT LIKE '%/passed/%'", f.project).Count(&failed).Error)
	assert.EqualValues(t, maxPerProject, passed, "the oldest passed one went")
	assert.EqualValues(t, 1, failed)
	assert.Equal(t, http.StatusOK, f.read(f.project, failure, "Bearer "+f.owner).Code)
}

func Test_Sweep_DeletesOldAndOrphanedScreenshots_KeepsTheRest(t *testing.T) {
	f := newFixture(t, "")
	old, kept := f.upload(t, f.key, testPicture(t), http.StatusOK), f.upload(t, f.key, testPicture(t), http.StatusOK)
	orphan := f.upload(t, f.key, testPicture(t), http.StatusOK)
	db := storage.GetDb()
	days := config.GetEnv().SyntheticsScreenshotRetentionDays
	require.Equal(t, 14, days)
	require.NoError(t, db.Exec("UPDATE synthetic_screenshots SET created_at = ? WHERE id = ?",
		f.now.AddDate(0, 0, -days-1), old).Error)
	require.NoError(t, db.Exec("UPDATE synthetic_screenshots SET project_id = NULL WHERE id = ?", orphan).Error)

	require.NoError(t, f.service.sweep(context.Background()))

	files, err := filepath.Glob(filepath.Join(f.service.store.directory, keyPrefix, "*", "*", "*.jpg"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, kept+".jpg", filepath.Base(files[0]))
	assert.Equal(t, http.StatusNotFound, f.read(f.project, old, "Bearer "+f.owner).Code)
	assert.Equal(t, http.StatusOK, f.read(f.project, kept, "Bearer "+f.owner).Code)
}

// Screenshots share the bucket with segments but live outside the streams' prefixes.
func Test_Reconcile_DoesNotSeeScreenshots(t *testing.T) {
	bucketURL := "file://" + t.TempDir()
	f := newFixture(t, bucketURL)
	f.upload(t, f.key, testPicture(t), http.StatusOK)
	bucket, err := segments.NewObjectStore(t.Context(), bucketURL)
	require.NoError(t, err)
	stored := 0
	require.NoError(t, bucket.List(t.Context(), keyPrefix+"/", func(segments.ObjectInfo) error { stored++; return nil }))
	require.Equal(t, 1, stored)

	result, err := segments.Reconcile(t.Context(), bucket, segments.ReconcileOptions{
		Streams: []string{"logs", "spans", "metrics"}, DataDir: t.TempDir(),
	})
	require.NoError(t, err)
	assert.Zero(t, result.ObjectsListed)
}

func newFixture(t *testing.T, bucketURL string) *fixture {
	t.Helper()
	require.NoError(t, storage.GetDb().Exec("DELETE FROM synthetic_screenshots").Error)
	now := time.Now().UTC()
	service := &Service{slog.New(slog.DiscardHandler), &store{bucketURL: bucketURL, directory: t.TempDir()},
		func() time.Time { return now }}
	controller := &Controller{
		service, rate_limit.NewNamedRateLimiter("synthetic-screenshots"),
		rate_limit.NewNamedRateLimiter("synthetic-screenshots-passed"),
	}
	router := projects_testing.CreateTestRouter(projects_controllers.GetProjectController(),
		projects_controllers.GetMembershipController(), api_keys.GetApiKeyController(), controller)
	controller.RegisterReceiver(router)
	owner := users_testing.CreateTestUser(users_enums.UserRoleAdmin)
	project := projects_testing.CreateTestProject("Screens "+uuid.NewString()[:8], owner, router)
	key := api_keys.CreateTestApiKey("probe", project.ID, owner.Token, router)
	return &fixture{router, service, project.ID, owner.Token, key.Token, now}
}

func (f *fixture) post(key string, picture []byte) *httptest.ResponseRecorder {
	return f.postTo(report.ScreenshotPath, key, picture)
}

func (f *fixture) postTo(path, key string, picture []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(picture))
	request.Header.Set("X-API-Key", key)
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	return recorder
}

func (f *fixture) upload(t *testing.T, key string, picture []byte, status int) string {
	t.Helper()
	answer := f.post(key, picture)
	require.Equal(t, status, answer.Code, answer.Body.String())
	var stored struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(answer.Body.Bytes(), &stored))
	return stored.ID
}

func (f *fixture) read(project uuid.UUID, id, auth string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+project.String()+"/synthetics/screenshots/"+id, nil)
	if auth != "" {
		request.Header.Set("Authorization", auth)
	}
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	return recorder
}

func testPicture(t *testing.T) []byte {
	t.Helper()
	var encoded bytes.Buffer
	require.NoError(t, jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 40, 30)), nil))
	return encoded.Bytes()
}

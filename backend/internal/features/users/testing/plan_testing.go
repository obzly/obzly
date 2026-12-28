package users_testing

import (
	"net/http"
	"testing"
	"time"

	users_dto "obzly/internal/features/users/dto"
	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
)

const (
	plansLock        = "user-plans"
	inFlightGrace    = 100 * time.Millisecond
	maxClearAttempts = 10
)

// HoldPlans gives the test an installation without plans that no other test package
// changes until it ends, and removes the plans it made. Plans are global: any project
// whose owner has none gets the DEFAULT one, and clearing them detaches every package's
// users and projects. For tests that create plans or need there to be none; one that only
// sets a project's limits uses projects_testing.CreateTestProjectWithoutPlan instead.
func HoldPlans(t *testing.T) {
	t.Helper()
	test_utils.AcquireExclusiveGlobalQueue(t, plansLock)
	clearPlans()
	t.Cleanup(clearPlans) // Runs before the lock's release, also when the test panics.
}

// clearPlans needs plansLock (see HoldPlans). Other packages create projects without it and
// may be saving one with the DEFAULT plan right now, which fails once the plan is gone. So
// it first stops handing that plan out, then deletes it when no row has pointed to it for
// inFlightGrace.
func clearPlans() {
	db := storage.GetDb()

	retired := db.Exec(
		"UPDATE user_plans SET type = ? WHERE type = ?",
		users_enums.UserPlanTypePro, users_enums.UserPlanTypeDefault,
	)
	if retired.Error != nil {
		panic(retired.Error)
	}

	var err error
	for range maxClearAttempts {
		for _, table := range []string{"users", "projects"} {
			if err := db.Exec("UPDATE " + table + " SET plan_id = NULL WHERE plan_id IS NOT NULL").Error; err != nil {
				panic(err)
			}
		}
		if retired.RowsAffected > 0 {
			time.Sleep(inFlightGrace)
		}
		// Fails when a request in flight pointed a row to a plan again.
		if err = db.Exec("DELETE FROM user_plans").Error; err == nil {
			return
		}
	}
	panic(err)
}

func CreateTestPlanViaAPI(
	t *testing.T,
	request users_dto.CreatePlanRequestDTO,
	adminToken string,
	router *gin.Engine,
) *users_models.UserPlan {
	var plan users_models.UserPlan
	test_utils.MakePostRequestAndUnmarshal(
		t,
		router,
		"/api/v1/plans",
		"Bearer "+adminToken,
		request,
		http.StatusOK,
		&plan,
	)
	return &plan
}

func CreateValidPlanRequest(name string, planType users_enums.UserPlanType) users_dto.CreatePlanRequestDTO {
	return users_dto.CreatePlanRequestDTO{
		Name:                 name,
		Type:                 planType,
		IsPublic:             true,
		WarningText:          "Test warning",
		UpgradeText:          "Test upgrade text",
		LogsPerSecondLimit:   100,
		MaxLogsAmount:        1000000,
		MaxLogsSizeMB:        1024,
		MaxLogsLifeDays:      30,
		MaxLogSizeKB:         256,
		AllowedProjectsCount: 5,
	}
}

func AssignPlanToUser(userID, planID string) {
	db := storage.GetDb()
	if err := db.Exec("UPDATE users SET plan_id = ? WHERE id = ?", planID, userID).Error; err != nil {
		panic(err)
	}
}

package logs_queryjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	logs_core "obzly/internal/features/logs/core"
	logs_querying "obzly/internal/features/logs/querying"
	metrics_querying "obzly/internal/features/metrics/querying"
	"obzly/internal/features/servicemap"
	traces_querying "obzly/internal/features/traces/querying"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/features/webanalytics"

	"github.com/google/uuid"
)

// documentKind runs one insight as a job: the same service call as its REST
// route, under the job's deadline, with the answer kept as one JSON document.
type documentKind struct {
	check func(json.RawMessage) error
	run   func(context.Context, uuid.UUID, json.RawMessage, *users_models.User) (any, error)
}

// kindError is an insight's own client error, with its route's status.
type kindError struct {
	status  int
	message string
}

func (e *kindError) Error() string {
	return e.message
}

// defaultKinds are the document kinds, each running its route's service call.
func defaultKinds() map[string]documentKind {
	logs := logs_querying.GetLogQueryService()
	traces := traces_querying.GetTraceQueryService()
	return map[string]documentKind{
		KindPatterns: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *logs_core.PatternsRequestDTO, user *users_models.User) (any, error) {
			return answerOf(logs.ExecutePatterns(ctx, project, request, user))
		}),
		KindPatternTrends: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *logs_core.PatternTrendsRequestDTO, user *users_models.User) (any, error) {
			return answerOf(logs.ExecutePatternTrends(ctx, project, request, user))
		}),
		KindExplain: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *logs_core.ExplainRequestDTO, user *users_models.User) (any, error) {
			return answerOf(logs.ExecuteExplain(ctx, project, request, user))
		}),
		KindVolume: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *logs_core.VolumeRequestDTO, user *users_models.User) (any, error) {
			return answerOf(logs.ExecuteVolume(ctx, project, request, user))
		}),
		KindHealthMap: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *logs_core.HealthMapRequestDTO, user *users_models.User) (any, error) {
			return answerOf(logs.ExecuteHealthMap(ctx, project, request, user))
		}),
		KindTraceSummary: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *traces_querying.TraceSummaryRequestDTO, user *users_models.User) (any, error) {
			return answerOf(traces.GetTraceSummary(ctx, project, request, user))
		}),
		KindServiceErrors: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *traces_querying.ServiceErrorsRequestDTO, user *users_models.User) (any, error) {
			return answerOf(traces.GetServiceErrors(ctx, project, request, user))
		}),
		KindServiceMap: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *TimeRangeJobRequestDTO, user *users_models.User) (any, error) {
			return answerOf(servicemap.GetServiceMapService().GetServiceMap(ctx, project, request.From, request.To,
				user))
		}),
		KindPromQL: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *metrics_querying.PromQLQueryRequestDTO, user *users_models.User) (any, error) {
			return answerOf(metrics_querying.GetMetricQueryService().PromQLQuery(ctx, project, request, user))
		}),
		KindWebAnalytics: documentKindOf(func(ctx context.Context, project uuid.UUID,
			request *WebAnalyticsJobRequestDTO, user *users_models.User) (any, error) {
			return answerOf(webanalytics.GetService().Report(ctx, user, project, webanalytics.ReportParams{
				From: request.From, To: request.To, Sources: request.Sources, Host: request.Host,
			}))
		}),
	}
}

func documentKindOf[T any](
	run func(context.Context, uuid.UUID, *T, *users_models.User) (any, error),
) documentKind {
	decode := func(raw json.RawMessage) (*T, error) {
		var request T
		if len(raw) == 0 {
			return nil, fmt.Errorf("%w: request is required for this kind", ErrInvalidRequest)
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, fmt.Errorf("%w: request: %v", ErrInvalidRequest, err)
		}
		return &request, nil
	}
	return documentKind{
		check: func(raw json.RawMessage) error {
			_, err := decode(raw)
			return err
		},
		run: func(ctx context.Context, project uuid.UUID, raw json.RawMessage, user *users_models.User) (any, error) {
			request, err := decode(raw)
			if err != nil {
				return nil, err
			}
			answer, err := run(ctx, project, request, user)
			if err != nil {
				return nil, clientError(err)
			}
			return answer, nil
		},
	}
}

// answerOf drops a typed nil, which as any would not be nil.
func answerOf[T any](answer *T, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return answer, nil
}

// clientError gives the insights' own client errors the status their routes
// answer with; anything else goes through describe.
func clientError(err error) error {
	var webValidation *webanalytics.ValidationError
	switch {
	case errors.Is(err, traces_querying.ErrInvalidSummaryRange), errors.Is(err, metrics_querying.ErrInvalidPromQL),
		errors.Is(err, webanalytics.ErrInvalidRange):
		return &kindError{http.StatusBadRequest, err.Error()}
	case errors.As(err, &webValidation):
		return &kindError{http.StatusBadRequest, webValidation.Message}
	case errors.Is(err, webanalytics.ErrForbidden):
		return &kindError{http.StatusForbidden, err.Error()}
	case errors.Is(err, metrics_querying.ErrPromQLTimeout):
		return &kindError{http.StatusRequestTimeout, err.Error()}
	case errors.Is(err, metrics_querying.ErrPromQLTooLarge):
		return &kindError{http.StatusUnprocessableEntity, err.Error()}
	}
	return err
}

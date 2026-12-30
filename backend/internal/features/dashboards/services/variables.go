package dashboards_services

import (
	"fmt"
	"regexp"

	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
)

// variableOnly is a condition value that is one variable and nothing else.
var variableOnly = regexp.MustCompile(`^\$\{(\w+)\}$`)

// WithoutUnsetConditions is query as the browser sends it while the variables
// in unset have no value: a condition whose value is only such a variable
// means "all", so it is left out, and a group with one child left becomes
// that child. dashboardVariables.ts must do the same, or a kept-fast
// dashboard's results are cached under keys nobody asks for.
func WithoutUnsetConditions(query *logs_core.QueryNode, unset map[string]bool) *logs_core.QueryNode {
	if query == nil || len(unset) == 0 {
		return query
	}
	if query.Condition != nil && query.Type == logs_core.QueryNodeTypeCondition {
		if isUnsetValue(query.Condition.Value, unset) {
			return nil
		}
		return query
	}
	if query.Logic == nil || query.Type != logs_core.QueryNodeTypeLogical {
		return query
	}
	changed := false
	children := make([]logs_core.QueryNode, 0, len(query.Logic.Children))
	for i := range query.Logic.Children {
		child := &query.Logic.Children[i]
		kept := WithoutUnsetConditions(child, unset)
		changed = changed || kept != child
		if kept != nil {
			children = append(children, *kept)
		}
	}
	switch {
	case !changed:
		return query
	case len(children) == 0:
		return nil
	case len(children) == 1 && query.Logic.Operator != logs_core.LogicalOperatorNot:
		return &children[0]
	default:
		return &logs_core.QueryNode{Type: query.Type,
			Logic: &logs_core.LogicalNode{Operator: query.Logic.Operator, Children: children}}
	}
}

func isUnsetValue(value any, unset map[string]bool) bool {
	isUnset := func(text string) bool {
		match := variableOnly.FindStringSubmatch(text)
		return match != nil && unset[match[1]]
	}
	switch typed := value.(type) {
	case string:
		return isUnset(typed)
	case []string:
		for _, item := range typed {
			if !isUnset(item) {
				return false
			}
		}
		return len(typed) > 0
	case []any:
		for _, item := range typed {
			if text, ok := item.(string); !ok || !isUnset(text) {
				return false
			}
		}
		return len(typed) > 0
	default:
		return false
	}
}

// unsetOnOpen are the variables without a value when a dashboard opens.
func unsetOnOpen(variables dashboards_models.Variables) map[string]bool {
	unset := map[string]bool{}
	for _, variable := range variables {
		if variable.DefaultValue == "" {
			unset[variable.Key] = true
		}
	}
	return unset
}

// leaveOutUnsetVariables is for a caller that sends a saved panel with ${key}
// left in its filter, as a control plane before v1.3.11 does: without it such
// a panel is empty until a value is picked. Only a key that is a variable of
// the panel's dashboard counts; any other text is searched for as it is.
func (s *DashboardService) leaveOutUnsetVariables(projectID uuid.UUID, panel *dashboards_models.Panel) error {
	source := panel.EffectiveSource()
	isLogs := source == dashboards_models.PanelSourceLogs || source == dashboards_models.PanelSourceLogsSQL
	if !isLogs || panel.ID == "" || !usesVariables(panel.Query) {
		return nil
	}
	holders, err := s.dashboardRepository.ListVariablesByPanel(projectID, panel.ID)
	if err != nil {
		return fmt.Errorf("%w: its dashboard's variables: %w", ErrPanelQueryFailed, err)
	}
	unset := map[string]bool{}
	for _, variables := range holders {
		for _, variable := range variables {
			unset[variable.Key] = true
		}
	}
	panel.Query = WithoutUnsetConditions(panel.Query, unset)
	return nil
}

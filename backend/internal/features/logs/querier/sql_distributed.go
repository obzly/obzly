package logs_querier

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query"
	"obzly/internal/storage/segments"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
)

// sqlDistributed (QUERY_SQL_DISTRIBUTED, default on): a SQL-mode statement the
// planner proves decomposable runs as fragments on the queriers (decomposeSQL).
var sqlDistributed atomic.Bool

// mergeSandboxMemory caps the handle merging a decomposed statement's
// fragment results: per-group partial aggregates, far smaller than the scan.
const mergeSandboxMemory = 256 << 20

// errNotDecomposable: the statement isn't one decomposeSQL can split; it runs
// in a sandbox over the whole window instead.
var errNotDecomposable = errors.New("statement is not decomposable")

// decomposableAggregates are the aggregates whose fragment partials merge
// exactly (an average as a sum and a count).
var decomposableAggregates = map[string]bool{
	"count_star": true, "count": true, "sum": true, "min": true, "max": true, "avg": true, "mean": true,
}

// decomposableFunctions are the scalar functions and operators a decomposed
// statement may call. Its fragments run on the queriers' own DuckDB handles,
// not in a sandbox, so this is an allowlist of pure functions: nothing that
// reads files, settings or the catalog. Anything else runs sandboxed.
var decomposableFunctions = map[string]bool{
	"+": true, "-": true, "*": true, "/": true, "//": true, "%": true, "||": true, "^": true, "**": true,
	"~~": true, "!~~": true, "~~*": true, "!~~*": true, "~~~": true, "->>": true, "->": true,
	"lower": true, "upper": true, "lcase": true, "ucase": true, "length": true, "strlen": true,
	"char_length": true, "len": true, "substr": true, "substring": true, "left": true, "right": true,
	"trim": true, "ltrim": true, "rtrim": true, "replace": true, "concat": true, "concat_ws": true,
	"contains": true, "starts_with": true, "ends_with": true, "prefix": true, "suffix": true, "strpos": true,
	"instr": true, "position": true, "regexp_matches": true, "regexp_extract": true, "regexp_replace": true,
	"regexp_full_match": true, "split_part": true, "md5": true, "hash": true, "lpad": true, "rpad": true,
	"json_extract": true, "json_extract_string": true, "json_extract_path": true, "json_extract_path_text": true,
	"json_value": true, "json_valid": true, "json_type": true, "json_exists": true, "json_array_length": true,
	"date_trunc": true, "datetrunc": true, "time_bucket": true, "date_part": true, "datepart": true,
	"epoch": true, "epoch_ms": true, "epoch_us": true, "epoch_ns": true, "to_timestamp": true, "strftime": true,
	"make_timestamp": true, "year": true, "month": true, "day": true, "hour": true, "minute": true, "second": true,
	"dayofweek": true, "dayofyear": true, "week": true, "isodow": true, "now": true, "current_timestamp": true,
	"get_current_timestamp": true, "today": true, "current_date": true,
	"to_seconds": true, "to_minutes": true, "to_hours": true, "to_days": true, "to_milliseconds": true,
	"abs": true, "round": true, "floor": true, "ceil": true, "ceiling": true, "ln": true, "log": true,
	"log10": true, "log2": true, "exp": true, "pow": true, "power": true, "sqrt": true, "sign": true,
	"greatest": true, "least": true, "ifnull": true, "nullif": true, "coalesce": true, "if": true, "iff": true,
	"array_extract": true, "list_extract": true, "list_element": true,
}

// clockFunction finds the decomposableFunctions that read the clock.
var clockFunction = regexp.MustCompile(`(?i)\b(now|today|current_date|current_timestamp|get_current_timestamp)\b`)

// decomposableClasses are the expression kinds a decomposed statement may
// hold besides FUNCTION (checked by name) and COLUMN_REF.
var decomposableClasses = map[string]bool{
	"CONSTANT": true, "COMPARISON": true, "CONJUNCTION": true, "OPERATOR": true, "CASE": true, "CAST": true,
	"BETWEEN": true,
}

// decomposedSQL is a user statement split for query.Coordinator: fragments
// group the window's rows by the statement's keys into partial aggregates;
// final merges them (over the "results" view) and applies the statement's
// own select list, HAVING, ORDER BY and LIMIT.
type decomposedSQL struct {
	fragment string
	final    string
}

// SetSQLDistributed turns running decomposable SQL-mode statements on the
// queriers on or off. Call it at startup.
func SetSQLDistributed(on bool) {
	sqlDistributed.Store(on)
}

func init() {
	sqlDistributed.Store(true)
}

// decomposeSQL splits statement when it is a single grouped aggregate over
// "logs" whose aggregates are count, sum, min, max or avg (no DISTINCT or
// ORDER BY inside them), whose expressions are plain ones from the
// decomposableFunctions allowlist (no subquery, window, CTE or join), and
// whose output reads only its group keys and aggregates. Anything else:
// errNotDecomposable.
func decomposeSQL(db *sql.DB, statement string, names []string) (*decomposedSQL, error) {
	var serialized string
	if err := db.QueryRow("SELECT json_serialize_sql(?::VARCHAR)::VARCHAR", statement).Scan(&serialized); err != nil {
		return nil, errNotDecomposable
	}
	var parsed struct {
		Error      bool `json:"error"`
		Statements []struct {
			Node map[string]any `json:"node"`
		} `json:"statements"`
	}
	if err := json.Unmarshal([]byte(serialized), &parsed); err != nil || parsed.Error || len(parsed.Statements) != 1 {
		return nil, errNotDecomposable
	}
	node := parsed.Statements[0].Node
	plan := &decomposition{tableNames: map[string]bool{"logs": true}}
	if err := plan.check(node); err != nil {
		return nil, err
	}
	fragmentNode := cloneNode(node)
	fragmentNode["select_list"] = plan.fragmentSelect()
	fragmentNode["group_expressions"] = plan.groupNodes()
	fragmentNode["group_sets"] = groupSets(len(plan.groups))
	fragmentNode["having"] = nil
	fragmentNode["modifiers"] = []any{}
	fragmentSQL, err := deserializeSQL(db, fragmentNode)
	if err != nil {
		return nil, errNotDecomposable
	}

	outer := cloneNode(node)
	outer["from_table"] = map[string]any{
		"type": "BASE_TABLE", "alias": "", "sample": nil, "query_location": 0, "schema_name": "",
		"table_name": "__merged", "column_name_alias": []any{}, "catalog_name": "", "at_clause": nil,
	}
	outer["where_clause"] = nil
	outer["group_expressions"] = []any{}
	outer["group_sets"] = []any{}
	outer["having"] = nil
	aliases := map[string]bool{}
	var selectList []any
	items, _ := node["select_list"].([]any)
	if len(names) != len(items) {
		return nil, errNotDecomposable
	}
	for i, item := range items {
		substituted, ok := plan.substitute(item).(map[string]any)
		original, isMap := item.(map[string]any)
		if !ok || !isMap {
			return nil, errNotDecomposable
		}
		if err := plan.requireOnlyMerged(substituted, nil); err != nil {
			return nil, err
		}
		if alias := strings.ToLower(stringField(original, "alias")); alias != "" {
			aliases[alias] = true
		}
		// The column keeps the name the statement gives it.
		substituted["alias"] = names[i]
		selectList = append(selectList, substituted)
	}
	outer["select_list"] = selectList
	if having, ok := node["having"].(map[string]any); ok {
		substituted := plan.substitute(having)
		if err := plan.requireOnlyMerged(substituted, nil); err != nil {
			return nil, err
		}
		outer["where_clause"] = substituted
	}
	var modifiers []any
	userModifiers, _ := node["modifiers"].([]any)
	for _, modifier := range userModifiers {
		substituted := plan.substitute(modifier)
		if err := plan.requireOnlyMerged(substituted, aliases); err != nil {
			return nil, err
		}
		modifiers = append(modifiers, substituted)
	}
	if modifiers == nil {
		modifiers = []any{}
	}
	outer["modifiers"] = modifiers
	outerSQL, err := deserializeSQL(db, outer)
	if err != nil {
		return nil, errNotDecomposable
	}

	var merged []string
	for i := range plan.groups {
		merged = append(merged, groupColumn(i))
	}
	for i, aggregate := range plan.aggregates {
		merged = append(merged, aggregate.merge(i)+" AS "+aggregateColumn(i))
	}
	inner := "SELECT " + strings.Join(merged, ", ") + " FROM results"
	if len(plan.groups) > 0 {
		keys := make([]string, len(plan.groups))
		for i := range plan.groups {
			keys[i] = groupColumn(i)
		}
		inner += " GROUP BY " + strings.Join(keys, ", ")
	}
	// Promoted-field tokens are resolved in fragment SQL text: a statement
	// spelling one (in a string) could break out of its quotes.
	if strings.Contains(fragmentSQL, "{{") || strings.Contains(outerSQL, "{{") {
		return nil, errNotDecomposable
	}
	return &decomposedSQL{fragment: fragmentSQL, final: "WITH __merged AS (" + inner + ") " + outerSQL}, nil
}

// decomposition collects a statement's group keys and aggregates.
type decomposition struct {
	// tableNames: "logs" and its alias, the qualifiers a column may carry.
	tableNames map[string]bool
	groups     []map[string]any
	groupKeys  []string
	aggregates []decomposedAggregate
}

// decomposedAggregate is one distinct aggregate of the statement.
type decomposedAggregate struct {
	key  string
	node map[string]any
}

// check validates the statement's shape and collects its keys and aggregates.
func (d *decomposition) check(node map[string]any) error {
	if stringField(node, "type") != "SELECT_NODE" || node["sample"] != nil || node["qualify"] != nil ||
		stringField(node, "aggregate_handling") != "STANDARD_HANDLING" {
		return errNotDecomposable
	}
	if cteMap, _ := node["cte_map"].(map[string]any); cteMap != nil {
		if entries, _ := cteMap["map"].([]any); len(entries) > 0 {
			return errNotDecomposable
		}
	}
	from, _ := node["from_table"].(map[string]any)
	if from == nil || stringField(from, "type") != "BASE_TABLE" ||
		!strings.EqualFold(stringField(from, "table_name"), "logs") || stringField(from, "schema_name") != "" ||
		stringField(from, "catalog_name") != "" || from["sample"] != nil || from["at_clause"] != nil {
		return errNotDecomposable
	}
	if aliases, _ := from["column_name_alias"].([]any); len(aliases) > 0 {
		return errNotDecomposable
	}
	if alias := stringField(from, "alias"); alias != "" {
		d.tableNames[strings.ToLower(alias)] = true
	}
	selectList, _ := node["select_list"].([]any)
	if len(selectList) == 0 {
		return errNotDecomposable
	}
	for _, item := range selectList {
		if err := d.checkExpression(item, true, false); err != nil {
			return err
		}
	}
	if where := node["where_clause"]; where != nil {
		if err := d.checkExpression(where, false, false); err != nil {
			return err
		}
	}
	if having := node["having"]; having != nil {
		if err := d.checkExpression(having, true, false); err != nil {
			return err
		}
	}
	if err := d.collectGroups(node, selectList); err != nil {
		return err
	}
	modifiers, _ := node["modifiers"].([]any)
	for _, modifier := range modifiers {
		if err := d.checkModifier(modifier); err != nil {
			return err
		}
	}
	if len(d.aggregates) == 0 {
		return errNotDecomposable
	}
	return nil
}

// collectGroups resolves GROUP BY (positions and select aliases included).
func (d *decomposition) collectGroups(node map[string]any, selectList []any) error {
	groups, _ := node["group_expressions"].([]any)
	sets, _ := node["group_sets"].([]any)
	if len(groups) > 0 {
		if len(sets) != 1 {
			return errNotDecomposable
		}
		if set, ok := sets[0].([]any); !ok || len(set) != len(groups) {
			return errNotDecomposable
		}
	}
	if len(groups) == 0 && len(sets) > 1 {
		return errNotDecomposable
	}
	for _, group := range groups {
		expression, _ := group.(map[string]any)
		if stringField(expression, "class") == "CONSTANT" {
			value, _ := expression["value"].(map[string]any)
			position, ok := value["value"].(float64)
			if !ok || position < 1 || int(position) > len(selectList) {
				return errNotDecomposable
			}
			expression, _ = selectList[int(position)-1].(map[string]any)
		} else if name, ok := d.plainColumn(expression); ok && !isRawColumn(name) {
			found := false
			for _, item := range selectList {
				selected, _ := item.(map[string]any)
				if strings.EqualFold(stringField(selected, "alias"), name) {
					expression, found = selected, true
					break
				}
			}
			if !found {
				return errNotDecomposable
			}
		}
		if expression == nil {
			return errNotDecomposable
		}
		if err := d.checkExpression(expression, false, false); err != nil {
			return err
		}
		stripped := cloneNode(expression)
		stripped["alias"] = ""
		d.groups = append(d.groups, stripped)
		d.groupKeys = append(d.groupKeys, d.canonical(expression))
	}
	return nil
}

func (d *decomposition) checkModifier(modifier any) error {
	typed, _ := modifier.(map[string]any)
	switch stringField(typed, "type") {
	case "ORDER_MODIFIER":
		orders, _ := typed["orders"].([]any)
		for _, order := range orders {
			ordered, _ := order.(map[string]any)
			if err := d.checkExpression(ordered["expression"], true, false); err != nil {
				return err
			}
		}
		return nil
	case "LIMIT_MODIFIER":
		for _, key := range []string{"limit", "offset"} {
			if value := typed[key]; value != nil {
				if bound, _ := value.(map[string]any); stringField(bound, "class") != "CONSTANT" {
					return errNotDecomposable
				}
			}
		}
		return nil
	}
	return errNotDecomposable
}

// checkExpression allows only decomposable expressions; aggregates where
// aggregatesAllowed, never inside another.
func (d *decomposition) checkExpression(node any, aggregatesAllowed, insideAggregate bool) error {
	switch typed := node.(type) {
	case []any:
		for _, child := range typed {
			if err := d.checkExpression(child, aggregatesAllowed, insideAggregate); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		class, isExpression := typed["class"].(string)
		if !isExpression {
			for _, child := range typed {
				if err := d.checkExpression(child, aggregatesAllowed, insideAggregate); err != nil {
					return err
				}
			}
			return nil
		}
		switch {
		case class == "COLUMN_REF":
			return nil
		case class == "FUNCTION":
			return d.checkFunction(typed, aggregatesAllowed, insideAggregate)
		case decomposableClasses[class]:
			for key, child := range typed {
				if key == "value" || key == "cast_type" {
					continue
				}
				if err := d.checkExpression(child, aggregatesAllowed, insideAggregate); err != nil {
					return err
				}
			}
			return nil
		}
		return errNotDecomposable
	}
	return nil
}

func (d *decomposition) checkFunction(node map[string]any, aggregatesAllowed, insideAggregate bool) error {
	name := strings.ToLower(stringField(node, "function_name"))
	if stringField(node, "schema") != "" || stringField(node, "catalog") != "" || node["distinct"] == true ||
		node["export_state"] == true {
		return errNotDecomposable
	}
	if orderBys, _ := node["order_bys"].(map[string]any); orderBys != nil {
		if orders, _ := orderBys["orders"].([]any); len(orders) > 0 {
			return errNotDecomposable
		}
	}
	children, _ := node["children"].([]any)
	if decomposableAggregates[name] {
		if !aggregatesAllowed || insideAggregate || len(children) > 1 ||
			(name == "count_star") != (len(children) == 0) {
			return errNotDecomposable
		}
		if filter := node["filter"]; filter != nil {
			if err := d.checkExpression(filter, false, true); err != nil {
				return err
			}
		}
		if err := d.checkExpression(children, false, true); err != nil {
			return err
		}
		key := d.canonical(node)
		for _, aggregate := range d.aggregates {
			if aggregate.key == key {
				return nil
			}
		}
		stripped := cloneNode(node)
		stripped["alias"] = ""
		d.aggregates = append(d.aggregates, decomposedAggregate{key: key, node: stripped})
		return nil
	}
	if !decomposableFunctions[name] || node["filter"] != nil {
		return errNotDecomposable
	}
	return d.checkExpression(children, aggregatesAllowed, insideAggregate)
}

// fragmentSelect: the group keys, then each aggregate's partials.
func (d *decomposition) fragmentSelect() []any {
	var list []any
	for i, group := range d.groups {
		item := cloneNode(group)
		item["alias"] = groupColumn(i)
		list = append(list, item)
	}
	for i, aggregate := range d.aggregates {
		for _, partial := range aggregate.partials() {
			partial.node["alias"] = aggregateColumn(i) + partial.suffix
			list = append(list, partial.node)
		}
	}
	return list
}

func (d *decomposition) groupNodes() []any {
	nodes := make([]any, len(d.groups))
	for i, group := range d.groups {
		nodes[i] = cloneNode(group)
	}
	return nodes
}

// substitute replaces group keys and aggregates in node with the merged
// columns holding them, keeping aliases.
func (d *decomposition) substitute(node any) any {
	switch typed := node.(type) {
	case []any:
		result := make([]any, len(typed))
		for i, child := range typed {
			result[i] = d.substitute(child)
		}
		return result
	case map[string]any:
		if _, isExpression := typed["class"]; isExpression {
			key := d.canonical(typed)
			for i, groupKey := range d.groupKeys {
				if groupKey == key {
					return columnRef(groupColumn(i), stringField(typed, "alias"))
				}
			}
			for i, aggregate := range d.aggregates {
				if aggregate.key == key {
					return columnRef(aggregateColumn(i), stringField(typed, "alias"))
				}
			}
		}
		result := make(map[string]any, len(typed))
		for key, child := range typed {
			result[key] = d.substitute(child)
		}
		return result
	}
	return node
}

// requireOnlyMerged: after substitute, node may read only merged columns (and,
// in ORDER BY, the select list's aliases).
func (d *decomposition) requireOnlyMerged(node any, aliases map[string]bool) error {
	switch typed := node.(type) {
	case []any:
		for _, child := range typed {
			if err := d.requireOnlyMerged(child, aliases); err != nil {
				return err
			}
		}
	case map[string]any:
		if stringField(typed, "class") == "COLUMN_REF" {
			parts, _ := typed["column_names"].([]any)
			if len(parts) == 1 {
				name, _ := parts[0].(string)
				if strings.HasPrefix(name, "__g") || strings.HasPrefix(name, "__a") || aliases[strings.ToLower(name)] {
					return nil
				}
			}
			return errNotDecomposable
		}
		if stringField(typed, "class") == "FUNCTION" &&
			decomposableAggregates[strings.ToLower(stringField(typed, "function_name"))] {
			return errNotDecomposable
		}
		for _, child := range typed {
			if err := d.requireOnlyMerged(child, aliases); err != nil {
				return err
			}
		}
	}
	return nil
}

// canonical is node's shape without aliases or positions, its column
// references lowercased and unqualified: what makes two expressions equal.
func (d *decomposition) canonical(node map[string]any) string {
	encoded, _ := json.Marshal(d.normalize(node))
	return string(encoded)
}

func (d *decomposition) normalize(node any) any {
	switch typed := node.(type) {
	case []any:
		result := make([]any, len(typed))
		for i, child := range typed {
			result[i] = d.normalize(child)
		}
		return result
	case map[string]any:
		if name, ok := d.plainColumn(typed); ok {
			return map[string]any{"class": "COLUMN_REF", "column": name}
		}
		result := make(map[string]any, len(typed))
		for key, child := range typed {
			if key == "alias" || key == "query_location" {
				continue
			}
			result[key] = d.normalize(child)
		}
		return result
	}
	return node
}

// plainColumn is a column reference's lowercased name without a qualifier
// naming "logs" (or its alias).
func (d *decomposition) plainColumn(node map[string]any) (string, bool) {
	if stringField(node, "class") != "COLUMN_REF" {
		return "", false
	}
	parts, _ := node["column_names"].([]any)
	if len(parts) == 2 {
		qualifier, _ := parts[0].(string)
		if !d.tableNames[strings.ToLower(qualifier)] {
			return "", false
		}
		parts = parts[1:]
	}
	if len(parts) != 1 {
		return "", false
	}
	name, _ := parts[0].(string)
	return strings.ToLower(name), true
}

// partialAggregate is a fragment aggregate and its column's suffix.
type partialAggregate struct {
	suffix string
	node   map[string]any
}

// partials are the fragment aggregates an aggregate merges from: an
// average's sum ("s") and count ("c"), any other itself ("").
func (a decomposedAggregate) partials() []partialAggregate {
	name := strings.ToLower(stringField(a.node, "function_name"))
	if name != "avg" && name != "mean" {
		return []partialAggregate{{"", cloneNode(a.node)}}
	}
	sum, count := cloneNode(a.node), cloneNode(a.node)
	sum["function_name"], count["function_name"] = "sum", "count"
	return []partialAggregate{{"s", sum}, {"c", count}}
}

// merge is the SQL merging aggregate i's partials over the fragments.
func (a decomposedAggregate) merge(i int) string {
	column := aggregateColumn(i)
	switch strings.ToLower(stringField(a.node, "function_name")) {
	case "count_star", "count":
		return "CAST(sum(" + column + ") AS BIGINT)"
	case "avg", "mean":
		return "CAST(sum(" + column + "s) AS DOUBLE) / NULLIF(sum(" + column + "c), 0)"
	case "min":
		return "min(" + column + ")"
	case "max":
		return "max(" + column + ")"
	default:
		return "sum(" + column + ")"
	}
}

func groupColumn(i int) string {
	return "__g" + strconv.Itoa(i)
}

func aggregateColumn(i int) string {
	return "__a" + strconv.Itoa(i)
}

func columnRef(name, alias string) map[string]any {
	return map[string]any{
		"class": "COLUMN_REF", "type": "COLUMN_REF", "alias": alias, "query_location": 0,
		"column_names": []any{name},
	}
}

func groupSets(n int) []any {
	if n == 0 {
		return []any{}
	}
	set := make([]any, n)
	for i := range set {
		set[i] = float64(i)
	}
	return []any{set}
}

func isRawColumn(name string) bool {
	for _, column := range rawColumnTypes {
		if column.name == name {
			return true
		}
	}
	return false
}

// cloneNode deep-copies a parse tree node.
func cloneNode(node map[string]any) map[string]any {
	encoded, _ := json.Marshal(node)
	var copied map[string]any
	_ = json.Unmarshal(encoded, &copied)
	return copied
}

// deserializeSQL turns a SELECT node back into SQL text with DuckDB's own
// serializer, so quoting and precedence are DuckDB's.
func deserializeSQL(db *sql.DB, node map[string]any) (string, error) {
	encoded, err := json.Marshal(map[string]any{
		"error": false, "statements": []any{map[string]any{"node": node, "named_param_map": []any{}}},
	})
	if err != nil {
		return "", err
	}
	var text string
	if err := db.QueryRow("SELECT json_deserialize_sql(?::JSON)", string(encoded)).Scan(&text); err != nil {
		return "", err
	}
	return text, nil
}

// executeDecomposedSQL runs a decomposed statement over the window: its
// fragments on the queriers (each reads its segments' rows of the project and
// window, filtered, as "logs"), their partial aggregates merged in a sandbox.
// errNotDecomposable when it can't run that way (the caller sandboxes it). A
// statement naming what doesn't exist is refused here, before anything is read.
func (q *LogQuerier) executeDecomposedSQL(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.ExecuteSQLQueryRequestDTO,
	statement string,
	columns []string,
	shape tableShape,
	from, to time.Time,
	read resultRead,
) (*logs_core.SQLQueryResponseDTO, error) {
	started := time.Now()
	// The queriers' clock can't be set to an alert rule's time (pinClock).
	pinned := segments.TailReadOf(ctx) != nil && clockFunction.MatchString(statement)
	if pinned || !sqlDistributed.Load() || q.coordinator.RemoteExecutors() == 0 {
		return nil, cmp.Or(checkBinds(statement), errNotDecomposable)
	}
	// It must bind as written, and its columns keep their names. Another
	// error can come from running on no rows: the sandbox tells.
	names, err := resultColumnsWithAllColumns(statement)
	if err != nil {
		return nil, cmp.Or(checkBinds(statement), errNotDecomposable)
	}
	decomposed, err := decomposeSQL(q.db, statement, names)
	if err != nil {
		return nil, err
	}
	var records []*segments.SegmentRecord
	if shape.hints != nil {
		records, err = q.segmentRepo.PlanSegments(projectID, q.stream, from, to, *shape.hints)
	} else {
		records, err = q.segmentRepo.ListByTimeRange(projectID, q.stream, from, to)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list segments for project: %w", err)
	}
	if err := q.checkSQLScanBudget(records, to, request.ScanBudget); err != nil {
		return nil, err
	}
	tail, ordered := q.searchInputs(ctx, projectID, records, from, to, false)

	scanColumns := []string{}
	for _, column := range rawColumnTypes {
		if columns == nil || containsString(columns, column.name) {
			scanColumns = append(scanColumns, column.name)
		}
	}
	if len(scanColumns) == 0 {
		scanColumns = []string{"timestamp"}
	}
	source := "SELECT " + strings.Join(scanColumns, ", ") + " FROM " + query.SourcePlaceholder +
		" WHERE project_id = ? AND timestamp >= ? AND timestamp <= ?"
	args := []any{projectID.String(), from, to}
	var skips segmentSkips
	if shape.rawFilter != "" {
		source += " AND (" + shape.rawFilter + ")"
		args = append(args, shape.rawFilterArgs...)
		skips = requiredSkips(request.Filter)
	}

	var response *logs_core.SQLQueryResponseDTO
	err = q.coordinator.Query(query.WithFragmentsUntilDeadline(ctx), query.Request{
		Stream: q.stream, Segments: ordered, LocalFiles: tail,
		FragmentSQL: "WITH logs AS (" + source + ") " + decomposed.fragment, FragmentArgs: args,
		ScanBudget: request.ScanBudget, Tokens: skips.tokens, TraceIDs: skips.traceIDs,
		Merge: func(ctx context.Context, results []string) error {
			response, err = q.mergeDecomposed(ctx, decomposed.final, results, read)
			return err
		},
	}, nil)
	var budget *query.ScanBudgetError
	switch {
	case errors.As(err, &budget), errors.Is(err, segments.ErrScratchFull):
		return nil, err
	case errors.Is(err, query.ErrNoData):
		// No file: the sandbox answers an empty window (one row for a
		// global aggregate).
		return nil, errNotDecomposable
	case err != nil:
		// A fragment's error (a bad cast in one row) reads as the sandbox
		// tells it, as a 400 rather than a fragment failure.
		if ctx.Err() == nil {
			logger.GetLogger().Info("Decomposed SQL failed, running it in a sandbox", "error", err)
			return nil, errNotDecomposable
		}
		return nil, err
	}
	response.ExecutedInMs = time.Since(started).String()
	return response, nil
}

// mergeDecomposed runs final over the fragment results on a sandboxed handle
// of its own (only those files readable, configuration locked).
func (q *LogQuerier) mergeDecomposed(
	ctx context.Context, final string, results []string, read resultRead,
) (*logs_core.SQLQueryResponseDTO, error) {
	admitted, release, err := segments.QueryMemoryGate().Admit(ctx, mergeSandboxMemory)
	if err != nil {
		return nil, err
	}
	defer release()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, fmt.Errorf("failed to open merge handle: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	spillDir, err := segments.ConfigureBudgetedMemory(db, fmt.Sprintf("%dMB", admitted/1_000_000),
		filepath.Join(q.queryDir, "spill"), 0)
	if spillDir != "" {
		defer func() { _ = os.RemoveAll(spillDir) }()
	}
	if err == nil {
		err = segments.SetHandleLimits(db, "", 2)
	}
	if err != nil {
		return nil, err
	}
	setup := []string{
		"CREATE TEMP VIEW results AS SELECT * FROM read_parquet(" + sqlStringList(results) + ", union_by_name=true)",
		"SET allowed_paths = " + sqlStringList(results),
	}
	for _, statement := range setup {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return nil, fmt.Errorf("failed to prepare merge handle: %w", err)
		}
	}
	if err := segments.LockSandbox(ctx, db); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, final)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var columnTypes []string
	if types, err := rows.ColumnTypes(); err == nil {
		for _, columnType := range types {
			columnTypes = append(columnTypes, columnType.DatabaseTypeName())
		}
	}
	columns, resultRows, truncated, err := scanSQLRows(rows, read)
	if err != nil {
		return nil, err
	}
	return &logs_core.SQLQueryResponseDTO{
		Columns: columns, ColumnTypes: columnTypes, Rows: resultRows, RowCount: len(resultRows), Truncated: truncated,
	}, nil
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

package segments

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// maxMadeSize caps what one expression of user SQL may make out of nothing,
// in characters or list entries. DuckDB computes a constant expression while
// it prepares a statement, and any expression for up to 2,048 rows at a time,
// and stops for neither its time limit nor its memory limit meanwhile. Values
// over 1 MB aren't returned anyway.
const maxMadeSize = 1_000_000

// maxListSteps: a list of any more steps multiplies past every cap.
const maxListSteps = 1024

// joins make a value as long as all their arguments together.
var joins = []string{"||", "concat", "concat_ws", "list_concat", "list_cat", "array_concat", "array_cat"}

// formatWidth is a width in a format string: {:>20} or %20d.
var formatWidth = regexp.MustCompile(`(?:\{[^{}:]*:[^\d{}]*|%[^\d{}%a-zA-Z\s]*)(\d+)`)

// checkMadeSizes refuses a statement with an expression that makes more than
// maxMadeSize, as far as the numbers written in it tell: repeat('a',
// 1500000000), or range(20000) for each entry of range(20000). It stops
// mistakes and the plain abuses, not a size read from the data. A table
// function is left out: DuckDB makes its rows bit by bit.
func checkMadeSizes(tree any) error {
	_, err := madeSize(tree, madeScope{times: 1})
	return err
}

// madeScope is what surrounds an expression inside a lambda: how often it is
// evaluated, and the largest value of the lambdas' parameters.
type madeScope struct {
	times  float64
	params map[string]float64
}

// madeSize is about how large a value node makes, by the numbers written in
// it; a column counts as 1.
func madeSize(node any, scope madeScope) (float64, error) {
	switch typed := node.(type) {
	case []any:
		return largest(typed, scope)
	case map[string]any:
		switch typed["type"] {
		case "TABLE_FUNCTION":
			function, _ := typed["function"].(map[string]any)
			return madeSize(function["children"], scope)
		case "VALUE_CONSTANT":
			value, _ := typed["value"].(map[string]any)
			text, _ := value["value"].(string)
			return max(1, float64(len(text))), nil
		case "ARRAY_CONSTRUCTOR":
			return total(children(typed), scope)
		case "FUNCTION":
			return functionSize(typed, scope)
		}
		size := 1.0
		for _, child := range typed {
			childSize, err := madeSize(child, scope)
			if err != nil {
				return 0, err
			}
			size = max(size, childSize)
		}
		return size, nil
	}
	return 1, nil
}

func functionSize(function map[string]any, scope madeScope) (float64, error) {
	name, _ := function["function_name"].(string)
	name = strings.ToLower(name)
	args := children(function)
	if i := slices.IndexFunc(args, isLambda); i > 0 {
		return lambdaSize(name, args, i, scope)
	}
	sizes := make([]float64, len(args))
	for i, arg := range args {
		var err error
		if sizes[i], err = madeSize(arg, scope); err != nil {
			return 0, err
		}
	}
	number := func(i int) float64 {
		if i >= len(args) {
			return 0
		}
		return math.Abs(writtenNumber(args[i], scope))
	}

	var size float64
	switch {
	case (name == "range" || name == "generate_series") && len(args) > 0:
		size = rangeSize(args, scope)
	case name == "repeat" && len(args) == 2:
		size = sizes[0] * number(1)
	case name == "lpad", name == "rpad", name == "list_resize", name == "array_resize":
		size = number(1)
	case name == "bar":
		size = number(3)
	case (name == "format" || name == "printf") && len(args) > 0:
		size = writtenWidth(args[0])
	case (name == "replace" || name == "regexp_replace") && len(args) >= 3:
		size = sizes[0] * sizes[2]
	case name == "array_to_string" && len(args) == 2:
		size = sizes[0] * sizes[1]
	case slices.Contains(joins, name), name == "list_value", name == "list_pack":
		size = sum(sizes)
	default:
		for _, argSize := range sizes {
			size = max(size, argSize)
		}
		return max(1, size), nil
	}
	return max(1, size), checkMade(name, size, scope)
}

// lambdaSize is the size of a list function with a lambda, args[at]: its body
// runs for each entry of the list.
func lambdaSize(name string, args []any, at int, scope madeScope) (float64, error) {
	entries, err := largest(slices.Delete(slices.Clone(args), at, at+1), scope)
	if err != nil {
		return 0, err
	}
	lambda, _ := args[at].(map[string]any)
	inner := madeScope{times: scope.times * entries, params: map[string]float64{}}
	for param, value := range scope.params {
		inner.params[param] = value
	}
	value := entries
	for _, arg := range args[:at] {
		value = max(value, math.Abs(writtenNumber(arg, scope)))
	}
	params := columnNames(lambda["lhs"])
	for _, param := range params {
		inner.params[param] = value
	}
	body, err := madeSize(lambda["expr"], inner)
	if err != nil {
		return 0, err
	}
	size := entries * body
	if strings.HasSuffix(name, "reduce") && len(params) > 0 {
		// Each step can join the result so far to itself.
		if joined := joinedTimes(lambda["expr"], params[0], false); joined > 1 {
			size = max(size, math.Pow(joined, min(entries, maxListSteps)))
		}
	}
	return size, checkMade(name, size, scope)
}

func checkMade(name string, size float64, scope madeScope) error {
	if size *= scope.times; size > maxMadeSize {
		return fmt.Errorf("%s makes about %.3g characters or list entries here: at most %d are allowed",
			name, size, maxMadeSize)
	}
	return nil
}

// rangeSize is the number of entries of range(stop), range(start, stop) or
// range(start, stop, step), 1 for times.
func rangeSize(args []any, scope madeScope) float64 {
	if len(args) == 1 {
		return math.Abs(writtenNumber(args[0], scope))
	}
	size := math.Abs(writtenNumber(args[1], scope) - writtenNumber(args[0], scope))
	if len(args) > 2 {
		if step := math.Abs(writtenNumber(args[2], scope)); step > 0 {
			size /= step
		}
	}
	return size
}

// writtenNumber is the number an expression of literals gives, and about the
// largest one it holds otherwise. A column and a text count as 0.
func writtenNumber(node any, scope madeScope) float64 {
	typed, ok := node.(map[string]any)
	if !ok {
		return 0
	}
	switch typed["type"] {
	case "VALUE_CONSTANT":
		return constantNumber(typed["value"])
	case "OPERATOR_CAST":
		return writtenNumber(typed["child"], scope)
	case "COLUMN_REF":
		if names, _ := typed["column_names"].([]any); len(names) == 1 {
			name, _ := names[0].(string)
			return scope.params[strings.ToLower(name)]
		}
		return 0
	}
	var numbers []float64
	for _, child := range children(typed) {
		numbers = append(numbers, writtenNumber(child, scope))
	}
	name, _ := typed["function_name"].(string)
	if len(numbers) == 2 {
		a, b := numbers[0], numbers[1]
		switch strings.ToLower(name) {
		case "+", "add":
			return a + b
		case "-", "subtract":
			return a - b
		case "*", "multiply":
			return a * b
		case "/", "//", "divide":
			if b != 0 {
				return a / b
			}
		case "**", "^", "pow", "power":
			return math.Pow(a, b)
		}
	}
	if len(numbers) == 1 && name == "-" {
		return -numbers[0]
	}
	number := 0.0
	for _, candidate := range numbers {
		if math.Abs(candidate) > math.Abs(number) {
			number = candidate
		}
	}
	return number
}

func constantNumber(value any) float64 {
	constant, _ := value.(map[string]any)
	switch number := constant["value"].(type) {
	case float64:
		kind, _ := constant["type"].(map[string]any)
		if info, _ := kind["type_info"].(map[string]any); kind["id"] == "DECIMAL" {
			scale, _ := info["scale"].(float64)
			return number / math.Pow(10, scale)
		}
		return number
	case string:
		if parsed, err := strconv.ParseFloat(number, 64); err == nil && !math.IsNaN(parsed) {
			return parsed
		}
	case map[string]any: // HUGEINT
		upper, _ := number["upper"].(float64)
		lower, _ := number["lower"].(float64)
		return upper*math.Pow(2, 64) + lower
	}
	return 0
}

// writtenWidth is the largest width in a format string.
func writtenWidth(format any) float64 {
	typed, _ := format.(map[string]any)
	value, _ := typed["value"].(map[string]any)
	text, _ := value["value"].(string)
	width := 1.0
	for _, match := range formatWidth.FindAllStringSubmatch(text, -1) {
		if number, err := strconv.ParseFloat(match[1], 64); err == nil {
			width = max(width, number)
		}
	}
	return width
}

// joinedTimes is how often param ends up in one joined value; of a CASE only
// one branch does.
func joinedTimes(node any, param string, joining bool) float64 {
	switch typed := node.(type) {
	case []any:
		times := 0.0
		for _, child := range typed {
			times += joinedTimes(child, param, joining)
		}
		return times
	case map[string]any:
		if typed["type"] == "COLUMN_REF" {
			if joining && slices.Equal(columnNames(typed), []string{param}) {
				return 1
			}
			return 0
		}
		name, _ := typed["function_name"].(string)
		if args := children(typed); slices.Contains(joins, strings.ToLower(name)) {
			return joinedTimes(args, param, true)
		}
		times := 0.0
		for _, child := range typed {
			if branches, ok := child.([]any); ok && typed["type"] != "CASE_EXPR" {
				times = max(times, joinedTimes(branches, param, joining))
				continue
			} else if ok {
				for _, branch := range branches {
					check, _ := branch.(map[string]any)
					times = max(times, joinedTimes(check["then_expr"], param, joining))
				}
				continue
			}
			times = max(times, joinedTimes(child, param, joining))
		}
		return times
	}
	return 0
}

// columnNames are the columns node names, lowercased; of a lambda's left
// side its parameters.
func columnNames(node any) []string {
	switch typed := node.(type) {
	case []any:
		var names []string
		for _, child := range typed {
			names = append(names, columnNames(child)...)
		}
		return names
	case map[string]any:
		if typed["type"] == "COLUMN_REF" {
			var names []string
			parts, _ := typed["column_names"].([]any)
			for _, part := range parts {
				name, _ := part.(string)
				names = append(names, strings.ToLower(name))
			}
			return names
		}
		return columnNames(typed["children"])
	}
	return nil
}

func isLambda(node any) bool {
	typed, _ := node.(map[string]any)
	return typed["type"] == "LAMBDA"
}

func children(node map[string]any) []any {
	nodes, _ := node["children"].([]any)
	return nodes
}

func largest(nodes []any, scope madeScope) (float64, error) {
	size := 1.0
	for _, node := range nodes {
		nodeSize, err := madeSize(node, scope)
		if err != nil {
			return 0, err
		}
		size = max(size, nodeSize)
	}
	return size, nil
}

func total(nodes []any, scope madeScope) (float64, error) {
	size := 0.0
	for _, node := range nodes {
		nodeSize, err := madeSize(node, scope)
		if err != nil {
			return 0, err
		}
		size += nodeSize
	}
	return max(1, size), nil
}

func sum(sizes []float64) float64 {
	all := 0.0
	for _, size := range sizes {
		all += size
	}
	return all
}

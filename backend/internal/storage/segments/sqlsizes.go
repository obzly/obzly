package segments

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// maxMadeText caps one text user SQL makes out of nothing, in characters.
	// Values over 1 MB aren't returned anyway.
	maxMadeText = 1_000_000

	// maxMadeInAll caps what a statement's expressions make together, in
	// characters and list entries: well under a second of work.
	maxMadeInAll = 10_000_000
)

var (
	// listLoops run a lambda for each entry of their first argument.
	listLoops = []string{
		"list_transform", "array_transform", "list_apply", "array_apply", "apply",
		"list_filter", "array_filter", "filter", "list_reduce", "array_reduce", "reduce",
	}

	// formatWidths and printfWidths: {:0>20.3f} and %-20.3f, a width and a
	// precision.
	formatWidths = regexp.MustCompile(`\{[^{}:]*:(?:[^{}]?[<>=^])?[-+ ]?#?(\d+)?(?:\.(\d+))?[a-zA-Z]?\}`)
	printfWidths = regexp.MustCompile(`%[-+ #]*(\d+)?(?:\.(\d+))?[a-zA-Z]`)
)

// checkMadeSizes refuses a statement that is sure to make a huge value by the
// numbers written in it: repeat('a', 1500000000), or a loop over range(20000)
// for each entry of range(20000). DuckDB computes a constant expression while
// it prepares a statement, and any expression for up to 2,048 rows at a time,
// and stops for neither its time limit nor its memory limit meanwhile.
//
// It counts only what is certain. A size that depends on a column, a lambda's
// parameter, a condition or any other function passes, so that no everyday
// query is refused; this stops mistakes and plain abuses, not a crafted
// statement. Table functions are left out: DuckDB makes their rows bit by bit.
func checkMadeSizes(tree any) error {
	sizes := &madeSizes{}
	made, err := sizes.measure(tree, nil)
	if err != nil {
		return err
	}
	return sizes.add(made.repeated)
}

// madeSizes is what a statement makes in all, in characters and list entries.
type madeSizes struct {
	inAll float64
}

// lambdaScope is the lambda around an expression, with those around it.
type lambdaScope struct {
	depth  int // from 1
	params map[string]bool
	around *lambdaScope
}

// made is what an expression makes.
type made struct {
	// size is that of its value, at least: 1 for anything not known.
	size float64
	// repeated is what it makes each time the lambda around it runs.
	repeated float64
	// lambda is the depth of the outermost lambda whose parameter it reads,
	// 0 for none: DuckDB computes such an expression once, also in a lambda.
	lambda int
}

func (m *made) include(part made) {
	m.repeated += part.repeated
	if part.lambda > 0 && (m.lambda == 0 || part.lambda < m.lambda) {
		m.lambda = part.lambda
	}
}

func (s *madeSizes) measure(node any, scope *lambdaScope) (made, error) {
	result := made{size: 1}
	switch typed := node.(type) {
	case []any:
		for _, child := range typed {
			part, err := s.measure(child, scope)
			if err != nil {
				return made{}, err
			}
			result.include(part)
		}
	case map[string]any:
		switch typed["type"] {
		case "TABLE_FUNCTION":
			function, _ := typed["function"].(map[string]any)
			return s.measure(function["children"], scope)
		case "VALUE_CONSTANT":
			value, _ := typed["value"].(map[string]any)
			if text, ok := value["value"].(string); ok {
				result.size = float64(utf8.RuneCountInString(text))
			}
			return result, nil
		case "COLUMN_REF":
			result.lambda = scope.depthOf(typed)
			return result, nil
		case "OPERATOR_CAST":
			part, err := s.measure(typed["child"], scope)
			if child, _ := typed["child"].(map[string]any); child["type"] == "VALUE_CONSTANT" {
				part.size = 1
			}
			return part, err
		case "FUNCTION":
			return s.measureFunction(typed, scope)
		}
		for _, child := range typed {
			part, err := s.measure(child, scope)
			if err != nil {
				return made{}, err
			}
			result.include(part)
		}
		if typed["type"] == "CASE_EXPR" {
			// A branch may run for one entry only.
			repeated := result.repeated
			result.repeated = 0
			return result, s.add(repeated)
		}
	}
	return result, nil
}

func (s *madeSizes) measureFunction(function map[string]any, scope *lambdaScope) (made, error) {
	name, _ := function["function_name"].(string)
	name = strings.ToLower(name)
	args, _ := function["children"].([]any)
	result := made{size: 1}
	for _, clause := range []string{"filter", "order_bys"} {
		part, err := s.measure(function[clause], scope)
		if err != nil {
			return made{}, err
		}
		result.include(part)
	}
	if slices.Contains(listLoops, name) && len(args) > 1 {
		return s.measureLoop(name, args, result, scope)
	}

	first := 1.0
	for i, arg := range args {
		part, err := s.measure(arg, scope)
		if err != nil {
			return made{}, err
		}
		if i == 0 {
			first = part.size
		}
		result.include(part)
	}
	// count is a size written as an argument, 0 when it isn't sure.
	count := func(i int) float64 {
		if i >= len(args) {
			return 0
		}
		number, _ := writtenNumber(args[i])
		return max(0, number)
	}
	isText := true
	switch name {
	case "range", "generate_series":
		result.size, isText = rangeSize(args), false
	case "list_resize", "array_resize":
		result.size, isText = count(1), false
	case "repeat":
		result.size = first * count(1)
	case "lpad", "rpad", "bitstring":
		result.size = count(1)
	case "bar":
		result.size = count(3)
	case "format", "printf":
		result.size = writtenWidth(name, args)
	default:
		return result, s.settle(&result)
	}
	if isText && result.size > maxMadeText {
		return made{}, fmt.Errorf("%s makes a text of about %.3g characters: at most %d are allowed",
			name, result.size, maxMadeText)
	}
	result.repeated += result.size
	return result, s.settle(&result)
}

// measureLoop measures a list function that runs its lambda for each entry of
// a list.
func (s *madeSizes) measureLoop(name string, args []any, result made, scope *lambdaScope) (made, error) {
	list, err := s.measure(args[0], scope)
	if err != nil {
		return made{}, err
	}
	result.include(list)
	for _, arg := range args[1:] {
		lambda, _ := arg.(map[string]any)
		if lambda["type"] != "LAMBDA" {
			part, err := s.measure(arg, scope)
			if err != nil {
				return made{}, err
			}
			result.include(part)
			continue
		}
		inner := &lambdaScope{depth: 1, params: map[string]bool{}, around: scope}
		if scope != nil {
			inner.depth = scope.depth + 1
		}
		for _, param := range columnNames(lambda["lhs"]) {
			inner.params[param] = true
		}
		body, err := s.measure(lambda["expr"], inner)
		if err != nil {
			return made{}, err
		}
		if body.lambda == inner.depth {
			body.lambda = 0
		}
		body.repeated = list.size * (1 + body.repeated)
		result.include(body)
	}
	if strings.HasSuffix(name, "transform") || strings.HasSuffix(name, "apply") {
		result.size = list.size
	}
	return result, s.settle(&result)
}

// settle counts what an expression makes once, unless it depends on a lambda.
func (s *madeSizes) settle(result *made) error {
	if result.lambda > 0 {
		return nil
	}
	repeated := result.repeated
	result.repeated = 0
	return s.add(repeated)
}

func (s *madeSizes) add(size float64) error {
	if s.inAll += size; s.inAll > maxMadeInAll {
		return fmt.Errorf("the query makes about %.3g characters or list entries out of numbers written in it: "+
			"at most %d are allowed", s.inAll, maxMadeInAll)
	}
	return nil
}

// depthOf is the depth of the lambda whose parameter column is, 0 for none.
func (l *lambdaScope) depthOf(column map[string]any) int {
	names := columnNames(column)
	for ; l != nil && len(names) > 0; l = l.around {
		if l.params[names[0]] {
			return l.depth
		}
	}
	return 0
}

// columnNames are the parts of a column's name, lowercased; of a lambda's
// left side its parameters.
func columnNames(node any) []string {
	typed, _ := node.(map[string]any)
	names := []string{}
	if typed["type"] == "COLUMN_REF" {
		parts, _ := typed["column_names"].([]any)
		for _, part := range parts {
			name, _ := part.(string)
			names = append(names, strings.ToLower(name))
		}
		return names
	}
	params, _ := typed["children"].([]any)
	for _, param := range params {
		names = append(names, columnNames(param)...)
	}
	return names
}

// rangeSize is the number of entries of range(stop), range(start, stop) or
// range(start, stop, step), 0 when it isn't sure, as for times.
func rangeSize(args []any) float64 {
	numbers := make([]float64, len(args))
	for i, arg := range args {
		number, known := writtenNumber(arg)
		if !known {
			return 0
		}
		numbers[i] = number
	}
	switch {
	case len(numbers) == 1:
		return max(0, numbers[0])
	case len(numbers) == 2:
		return max(0, numbers[1]-numbers[0])
	case len(numbers) == 3 && numbers[2] != 0:
		return max(0, (numbers[1]-numbers[0])/numbers[2])
	}
	return 0
}

// writtenNumber is the number an expression of written numbers gives, if it
// is one.
func writtenNumber(node any) (float64, bool) {
	typed, _ := node.(map[string]any)
	switch typed["type"] {
	case "VALUE_CONSTANT":
		return constantNumber(typed["value"])
	case "OPERATOR_CAST":
		return writtenNumber(typed["child"])
	case "FUNCTION":
	default:
		return 0, false
	}
	name, _ := typed["function_name"].(string)
	args, _ := typed["children"].([]any)
	if len(args) == 1 && name == "-" {
		number, known := writtenNumber(args[0])
		return -number, known
	}
	if len(args) != 2 || !slices.Contains([]string{"+", "-", "*", "/", "//", "%", "**", "^", "<<"}, name) {
		return 0, false
	}
	a, aKnown := writtenNumber(args[0])
	b, bKnown := writtenNumber(args[1])
	if !aKnown || !bKnown {
		return 0, false
	}
	var number float64
	switch name {
	case "+":
		number = a + b
	case "-":
		number = a - b
	case "*":
		number = a * b
	case "/", "//":
		number = a / b
	case "%":
		number = math.Mod(a, b)
	case "**", "^":
		number = math.Pow(a, b)
	case "<<":
		number = a * math.Pow(2, b)
	}
	return number, isFinite(number)
}

func constantNumber(value any) (float64, bool) {
	constant, _ := value.(map[string]any)
	var number float64
	switch raw := constant["value"].(type) {
	case float64:
		number = raw
	case string:
		parsed, err := strconv.ParseFloat(raw, 64)
		return parsed, err == nil && isFinite(parsed)
	case map[string]any: // over 64 bits
		upper, _ := raw["upper"].(float64)
		lower, _ := raw["lower"].(float64)
		number = upper*math.Pow(2, 64) + lower
	default:
		return 0, false
	}
	kind, _ := constant["type"].(map[string]any)
	if info, _ := kind["type_info"].(map[string]any); kind["id"] == "DECIMAL" {
		scale, _ := info["scale"].(float64)
		number /= math.Pow(10, scale)
	}
	return number, isFinite(number)
}

func isFinite(number float64) bool {
	return !math.IsNaN(number) && !math.IsInf(number, 0)
}

// writtenWidth is the largest width or precision in a written format string,
// else 1.
func writtenWidth(function string, args []any) float64 {
	if len(args) == 0 {
		return 1
	}
	format, _ := args[0].(map[string]any)
	value, _ := format["value"].(map[string]any)
	text, _ := value["value"].(string)
	widths, escapes := formatWidths, []string{"{{", "}}"}
	if function == "printf" {
		widths, escapes = printfWidths, []string{"%%"}
	}
	for _, escape := range escapes {
		text = strings.ReplaceAll(text, escape, "")
	}
	width := 1.0
	for _, match := range widths.FindAllStringSubmatch(text, -1) {
		for _, digits := range match[1:] {
			if number, err := strconv.ParseFloat(digits, 64); err == nil {
				width = max(width, number)
			}
		}
	}
	return width
}

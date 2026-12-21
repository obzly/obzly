package logs_core

import "fmt"

// Limits on a filter's tree. Searches and saved filters (dashboard panels,
// alert rules) stay within the Max ones; storage refuses anything past the
// Storage ones, which leave room for the conditions features add to a
// saved filter (dashboard variables, insight scopes) before it runs.
const (
	MaxQueryDepth    = 10
	MaxQueryNodes    = 50
	MaxQueryChildren = 20

	storageQueryDepth    = 2 * MaxQueryDepth
	storageQueryNodes    = 4 * MaxQueryNodes
	storageQueryChildren = 5 * MaxQueryChildren
)

// CheckQueryComplexity refuses a filter deeper, larger or wider than the
// Max limits, as a QUERY_TOO_COMPLEX ValidationError (nil filters pass).
func CheckQueryComplexity(node *QueryNode) error {
	return checkComplexity(node, MaxQueryDepth, MaxQueryNodes, MaxQueryChildren)
}

// CheckStorageQueryComplexity is what the logs repository enforces on every
// filter it runs, whoever built it.
func CheckStorageQueryComplexity(node *QueryNode) error {
	return checkComplexity(node, storageQueryDepth, storageQueryNodes, storageQueryChildren)
}

func checkComplexity(node *QueryNode, maxDepth, maxNodes, maxChildren int) error {
	if node == nil {
		return nil
	}
	nodes := 0
	var walk func(node *QueryNode, depth int) error
	walk = func(node *QueryNode, depth int) error {
		nodes++
		if nodes > maxNodes {
			return &ValidationError{Code: ErrorQueryTooComplex,
				Message: fmt.Sprintf("the filter has more than %d conditions and groups", maxNodes)}
		}
		if depth > maxDepth {
			return &ValidationError{Code: ErrorQueryTooComplex,
				Message: fmt.Sprintf("the filter nests deeper than %d levels", maxDepth)}
		}
		if node.Type != QueryNodeTypeLogical || node.Logic == nil {
			return nil
		}
		if len(node.Logic.Children) > maxChildren {
			return &ValidationError{Code: ErrorQueryTooComplex,
				Message: fmt.Sprintf("a group of the filter has %d conditions, at most %d are allowed",
					len(node.Logic.Children), maxChildren)}
		}
		for i := range node.Logic.Children {
			if err := walk(&node.Logic.Children[i], depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(node, 0)
}

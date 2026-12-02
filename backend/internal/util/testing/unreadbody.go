package testing

import (
	"errors"
	"io"
	"testing"
)

type unreadableBody struct {
	t *testing.T
}

// UnreadableBody is a request body that fails the test when anything reads
// it: for checking a request is refused before its body is touched.
func UnreadableBody(t *testing.T) io.Reader {
	return &unreadableBody{t}
}

func (b *unreadableBody) Read([]byte) (int, error) {
	b.t.Error("the request body was read")
	return 0, errors.New("the request body must not be read")
}

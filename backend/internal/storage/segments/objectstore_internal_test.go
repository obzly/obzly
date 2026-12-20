package segments

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ReadOptions_OnAnS3Read_TurnOffTheChecksumSkippedLog(t *testing.T) {
	var perRead []func(*s3.Options)
	require.NoError(t, readOptions.BeforeRead(func(target any) bool {
		if p, ok := target.(**[]func(*s3.Options)); ok {
			*p = &perRead
			return true
		}
		return false
	}))
	require.Len(t, perRead, 1)
	options := s3.Options{}
	perRead[0](&options)
	assert.True(t, options.DisableLogOutputChecksumValidationSkipped)

	assert.NoError(t, readOptions.BeforeRead(func(any) bool { return false }), "other providers: nothing to set")
}

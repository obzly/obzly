package rum_core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_AddressDailyShare_IsATenthThatComesBackInADay(t *testing.T) {
	perSecond, burst := AddressDailyShare(DefaultDailyLimit)
	assert.InDelta(t, 200_000, burst, 0.001)
	assert.InDelta(t, 200_000, perSecond*24*60*60, 0.001)
}

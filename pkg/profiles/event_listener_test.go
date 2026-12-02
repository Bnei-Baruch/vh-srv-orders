package profiles

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEventQueueSize_Is1024(t *testing.T) {
	assert.Equal(t, 1024, eventQueueSize)
}

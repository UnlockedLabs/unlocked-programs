package database

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"gorm.io/gorm"
)

// Only a missing row answers 404; any other failure is a read error, so a
// dropped connection never tells the caller a record doesn't exist.
func TestNewCostNotFoundDBError(t *testing.T) {
	notFound := newCostNotFoundDBError(gorm.ErrRecordNotFound, "program cost")
	assert.Equal(t, http.StatusNotFound, notFound.Status)
	assert.Equal(t, "program cost not found", notFound.Message)

	dropped := newCostNotFoundDBError(errors.New("connection reset by peer"), "program cost")
	assert.Equal(t, http.StatusInternalServerError, dropped.Status)
	assert.Equal(t, "error getting program cost", dropped.Message)
}

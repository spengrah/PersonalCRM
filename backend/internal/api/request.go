package api

import (
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// ParseUUIDParam parses a path parameter as a UUID. On failure it writes a
// 400 validation error with a normalized message and returns ok=false, so the
// caller can `if !ok { return }`. The status (400) matches every prior hand-rolled
// path-param parse; only the message text is normalized, and no err.Error() leaks.
func ParseUUIDParam(c *gin.Context, param, resource string) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param(param))
	if err != nil {
		SendValidationError(c, "Invalid "+resource+" ID", "ID must be a valid UUID")
		return uuid.Nil, false
	}
	return id, true
}

// ParseIntParam parses a path parameter as a whole number. On failure it writes
// a 400 validation error and returns ok=false, like ParseUUIDParam.
func ParseIntParam(c *gin.Context, param string) (int, bool) {
	n, err := strconv.Atoi(c.Param(param))
	if err != nil {
		SendValidationError(c, "Invalid "+param, param+" must be a whole number")
		return 0, false
	}
	return n, true
}

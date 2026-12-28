package http_handlers

import (
	"time"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/utils"
)

// LoggerMiddleware adds logging to Gin using rs/zerolog. It also settles the
// request ID: an acceptable X-Request-Id is kept, otherwise one is created, and
// it is returned to the caller and passed on to the REST gateway.
func (h *httpProvider) LoggerMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		requestID := utils.RequestID(c.Request.Header.Get(utils.RequestIDHeader))
		c.Request.Header.Set(utils.RequestIDHeader, requestID)
		c.Writer.Header().Set(utils.RequestIDHeader, requestID)

		// Process the request
		c.Next()

		// Log the request and response details
		h.Dependencies.Log.Info().
			Str("method", c.Request.Method).
			Str("path", c.Request.URL.Path).
			Int("status", c.Writer.Status()).
			Int("size", c.Writer.Size()).
			Str("client_ip", c.ClientIP()).
			Str("request_id", requestID).
			Dur("latency", time.Since(start)).
			Msg("HTTP request")
	}
}

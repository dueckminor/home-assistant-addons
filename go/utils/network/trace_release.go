//go:build release

package network

import (
	"fmt"

	"github.com/gin-gonic/gin"
)

// newTraceMiddleware is a no-op in release builds: tracing is not compiled in.
func newTraceMiddleware(filename string) gin.HandlerFunc {
	if filename != "" {
		fmt.Printf("TRACE requested (%s), but tracing is not available in release builds\n", filename)
	}
	return nil
}

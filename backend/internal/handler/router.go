package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

type Dependencies struct{}

func NewRouter(_ Dependencies) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(corsMiddleware())

	api := r.Group("/api")
	{
		api.GET("/health", func(c *gin.Context) {
			OK(c, gin.H{
				"status":  "ok",
				"service": "tinyHarness",
			})
		})
	}

	r.NoRoute(func(c *gin.Context) {
		Fail(c, http.StatusNotFound, 404, "route not found")
	})

	return r
}

func corsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

package routes

import (
	"github.com/diva-21/minilink/controllers"
	"github.com/gin-gonic/gin"
)


func RegisterRoutes(router *gin.Engine , c *controllers.Controller){
	router.GET("/health",controllers.HealthCheck)

	router.POST("/api/create", c.Shorten)
	router.DELETE("/api/urls/:code", c.DeleteUrl)

	router.GET("/:code", c.Redirect)
}




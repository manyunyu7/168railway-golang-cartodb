package main

import (
	"log"
	"os"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
	"go-tiles-api/handlers"
)

func main() {
	// Load environment variables
	if err := godotenv.Load(); err != nil {
		log.Println("Warning: .env file not found, using system environment variables")
	}

	// Get server port from environment or use default
	port := os.Getenv("PORT")
	if port == "" {
		port = "8081"
	}

	// Set Gin mode from environment
	ginMode := os.Getenv("GIN_MODE")
	if ginMode == "release" {
		gin.SetMode(gin.ReleaseMode)
	} else {
		gin.SetMode(gin.DebugMode)
	}

	// Create router
	router := gin.Default()

	// Configure CORS
	router.Use(cors.New(cors.Config{
		AllowOrigins:     []string{"*"},
		AllowMethods:     []string{"GET", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Accept"},
		ExposeHeaders:    []string{"Content-Length"},
		AllowCredentials: false,
		MaxAge:           12 * time.Hour,
	}))

	// Initialize tile proxy handler
	tileHandler := handlers.NewTileProxyHandler()

	// Health check endpoint
	router.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{
			"status":  "ok",
			"service": "go-tiles-api",
			"version": "1.0.0",
		})
	})

	// Map tile endpoints
	router.GET("/tiles/:style/:z/:x/:y", tileHandler.ProxyCartoDB)
	router.GET("/stats", tileHandler.GetCacheStats)
	router.GET("/cache/clear", tileHandler.ClearCache)

	// Alternative paths for compatibility
	router.GET("/cartodb/:style/:z/:x/:y", tileHandler.ProxyCartoDB)
	router.GET("/:style/:z/:x/:y", tileHandler.ProxyCartoDB)

	// Start server
	log.Printf("Starting Go Tiles API server on port %s", port)
	if err := router.Run(":" + port); err != nil {
		log.Fatal("Failed to start server:", err)
	}
}
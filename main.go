package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/diva-21/minilink/controllers"
	"github.com/diva-21/minilink/routes"
	"github.com/diva-21/minilink/stores"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

func main() {

	fmt.Println("Starting Minilink...")

	if err := godotenv.Load(); err != nil {
		log.Fatal("Error in loading the env")
	}

	dbURL := fmt.Sprintf(
		"postgres://%s:%s@localhost:%s/%s",
		os.Getenv("POSTGRES_USER"),
		os.Getenv("POSTGRES_PASSWORD"),
		os.Getenv("POSTGRES_PORT"),
		os.Getenv("POSTGRES_DB"),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// DB Connection
	dbpool, err := stores.InitConnectionDB(ctx, dbURL)
	if err != nil {
		log.Fatalf("Error in initializing DB : %v", err)
	}

	defer dbpool.CloseDB()

	if err := dbpool.Migrate(ctx); err != nil {
		log.Fatalf("migrate %v : ", err)
	}

	// Redis Connection
	redisAddr := os.Getenv("REDIS_ADDR")
	redisPswd := os.Getenv("REDIS_PASSWORD")

	cache, err := stores.InitRedis(ctx, redisAddr, redisPswd)
	if err != nil {
		log.Printf("redis connection failed : %v", err)
	}
	defer func() {
		if err := cache.Close(); err != nil {
			log.Fatalf("redis close error : %v", err)
		}
	}()

	router := gin.Default()
	c := &controllers.Controller{
		Store: dbpool,
		Cache: cache,
	}
	routes.RegisterRoutes(router, c)

	if err := router.Run(":8080"); err != nil {
		log.Fatal(err)
	}
}

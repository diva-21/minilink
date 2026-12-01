package stores

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

type Cache struct {
	client *redis.Client
}

func InitRedis(ctx context.Context, addr, password string) (*Cache, error) {
	if addr == "" {
		return nil, fmt.Errorf("redis address cant be empty")
	}
	client := redis.NewClient(&redis.Options{
		Addr:         addr,
		Password:     password,
		DB:           0,
		PoolSize:     10,
		MinIdleConns: 2,
	})

	if err := client.Ping(ctx).Err(); err != nil {
		client.Close()
		return nil, fmt.Errorf("redis connection failed : %w", err)
	}

	fmt.Println("redis connected successfully")
	return &Cache{
		client: client,
	}, nil
}

func (c *Cache) Close() error {
	return c.client.Close()
}

// set : with ttl
// get
// delete
var PrefixKey string = "minilink:url:"

func (c *Cache) GetURL(ctx context.Context, shortcode string) (string, error) {
	key := PrefixKey + shortcode

	value, err := c.client.Get(ctx, key).Result()

	if errors.Is(err, redis.Nil) {
		// `GET key` command. It returns redis.Nil error when key does not exist.
		return "", ErrNotFound
	}

	if err != nil {
		return "", err
	}

	return value, nil
}

func (c *Cache) SetURL(ctx context.Context, shortcode, originalUrl string) error {
	key := PrefixKey + shortcode

	return c.client.Set(ctx, key, originalUrl, time.Hour).Err()
}

func (c *Cache) DeleteURL(ctx context.Context, shortcode string) error {
	key := PrefixKey + shortcode

	return c.client.Del(ctx, key).Err()
}

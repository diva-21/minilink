package controllers

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/diva-21/minilink/base62"
	"github.com/diva-21/minilink/stores"
	"github.com/gin-gonic/gin"
)

type Controller struct {
	Store *stores.Store
	Cache *stores.Cache
}

func HealthCheck(ctx *gin.Context) {
	ctx.JSON(http.StatusOK, gin.H{
		"status": "ok",
	})
}

type createRequest struct {
	OriginalUrl string `json:"original_url" binding:"required"`
}

func validateUrl(urlString string) bool {
	u, err := url.ParseRequestURI(urlString)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}
func (c *Controller) Shorten(ctx *gin.Context) {
	var req createRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "original_url is required"})
		return
	}

	if !validateUrl(req.OriginalUrl) {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "original_url must be abs http or https url "})
		return
	}

	// id generation using nextval
	id, err := c.Store.NextUrlID(ctx.Request.Context())
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate link id"})
		return
	}

	// base 62 encoding
	code, err := base62.EncodeBase62(id)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "failed to encode id"})
		return
	}

	// saving the encoded code in db
	linkData, err := c.Store.InsertUrl(ctx.Request.Context(), id, req.OriginalUrl, code)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "failed to not save url"})
		return
	}

	// add this in redis cache (cache warming)
	if c.Cache != nil {
		if err := c.Cache.SetURL(ctx.Request.Context(), code, req.OriginalUrl); err != nil {
			log.Printf("redis cache population failed : %v", err)
		}
	}

	shortenedUrl, err := generateShortUrl(ctx, linkData.Shortcode)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "failed to build short url"})
		return
	}
	// returning the response
	ctx.JSON(http.StatusCreated, gin.H{
		"original_url":  linkData.OriginalUrl,
		"created_at":    linkData.CreatedAt,
		"shortened_url": shortenedUrl,
	})

}

func (c *Controller) Redirect(ctx *gin.Context) {
	code := strings.TrimSpace(ctx.Param("code"))

	if code == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "short code is required"})
		return
	}
	_, err := base62.DecodeBase62(code)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid short code"})
		return
	}

	// 1. redis check
	// if redis has take the originalUrl , do the click increment and return
	// if not ; get originalUrl from psgl, and cache in redis ; and then   do the click increment and return
	// // NOTE : check if the actual url record exists in urls during clicks ( race condition btw redirect query and delete query  )
	//  if it gets 23503, then also remove it from redis cache if exists to prevent stale data redirects

	var destinationUrl string

	if c.Cache != nil {

		destinationUrl, err = c.Cache.GetURL(ctx.Request.Context(), code)
		if err == nil {
			// cache hit
			log.Printf("cache hit : %s ", code)
		} else {
			// cache miss or redis err
			if errors.Is(err, stores.ErrNotFound) {
				log.Printf("cache miss : %s", code)
			} else {
				log.Printf("redis get error : %v", err)
			}
			destinationUrl = ""
		}
	}

	// if cache miss, then query from psgl
	if destinationUrl == "" {
		destinationUrl, err := c.Store.GetOriginalUrl(ctx.Copy().Request.Context(), code)
		if err != nil {
			if errors.Is(err, stores.ErrNotFound) {
				ctx.JSON(http.StatusNotFound, gin.H{"error": "invalid short code"})
				return
			}
			log.Printf("Database lookup failed: code %q: %v", code, err)
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "could not retrieve original URL"})
			return
		}

		// populate back in redis
		if c.Cache != nil {
			if err := c.Cache.SetURL(ctx.Request.Context(), code, destinationUrl); err != nil {
				log.Printf("redis set error : code %q originalUrl %q ; %v", code, destinationUrl, err)
			}
		}
	}

	// record click in the psgl

	_, err = c.Store.RecordClickOnly(ctx.Request.Context(), code)

	if err != nil {
		if errors.Is(err, stores.ErrNotFound) {

			// url may have been deleted during cache lookup by another concurrent delete query
			// so delete it from cache to avoid staleness
			if c.Cache != nil {
				_ = c.Cache.DeleteURL(ctx.Request.Context(), code)
			}
			log.Printf("record click: code %q not found: %v", code, err)
			ctx.JSON(http.StatusNotFound, gin.H{"error": "invalid short code"})
			return
		}
		log.Printf("record click: code %q: %v", code, err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "could not record click"})
		return
	}

	// destinationUrl, _, err := c.Store.RecordClick(ctx.Request.Context(), code)
	// fmt.Println("Error is", err)
	// if err != nil {
	// 	if errors.Is(err, stores.ErrNotFound) {
	// 		log.Printf("record click: code %q not found: %v", code, err)
	// 		ctx.JSON(http.StatusNotFound, gin.H{"error": "invalid short code"})
	// 		return
	// 	}
	// 	log.Printf("record click: code %q: %v", code, err)
	// 	ctx.JSON(http.StatusInternalServerError, gin.H{"error": "could not record click"})
	// 	return
	// }

	// redirecting with 302 , not 301.
	ctx.Redirect(http.StatusFound, destinationUrl)

}

func (c *Controller) DeleteUrl(ctx *gin.Context) {
	code := strings.TrimSpace(ctx.Param("code"))

	if code == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "short code is required"})
		return
	}

	_, err := base62.DecodeBase62(code)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid short code"})
		return
	}

	deleted, err := c.Store.DeleteUrlByCode(ctx.Request.Context(), code)

	if err != nil {
		log.Printf("delete url: %v db delete failed : %v", code, err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete short code"})
		return
	}
	if !deleted {
		ctx.JSON(http.StatusNotFound, gin.H{"error": "short code not found"})
		return
	}

	// also remove it from cache
	if c.Cache != nil {
		if err := c.Cache.DeleteURL(ctx.Request.Context(), code); err != nil {
			log.Printf("redis deletion of url failed for %q : %v", code, err)
		}
	}

	ctx.JSON(http.StatusOK, gin.H{"deleted": true})
}

func generateShortUrl(c *gin.Context, code string) (string, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return "", fmt.Errorf("short code is empty")
	}
	if c.Request.Host == "" {
		return "", fmt.Errorf("request host is empty")
	}

	scheme := "http"
	if c.Request.TLS != nil {
		scheme = "https"
	}

	short, err := url.JoinPath(scheme+"://"+c.Request.Host, code)
	if err != nil {
		return "", fmt.Errorf("build short url: %w", err)
	}
	return short, nil
}

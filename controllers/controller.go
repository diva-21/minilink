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

	destinationUrl, _, err := c.Store.RecordClick(ctx.Request.Context(), code)
	fmt.Println("Error is", err)
	if err != nil {
		if errors.Is(err, stores.ErrNotFound) {
			log.Printf("record click: code %q not found: %v", code, err)
			ctx.JSON(http.StatusNotFound, gin.H{"error": "invalid short code"})
			return
		}
		log.Printf("record click: code %q: %v", code, err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "could not record click"})
		return
	}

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

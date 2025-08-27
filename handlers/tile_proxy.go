package handlers

import (
	"crypto/md5"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

type TileProxyHandler struct {
	cacheDir      string
	cacheTTL      time.Duration
	memoryCache   map[string]*CacheEntry
	cacheMutex    sync.RWMutex
	client        *http.Client
	requestCount  int64
	cacheHits     int64
	cacheMisses   int64
	totalBytes    int64
	subdomainIdx  uint32
}

type CacheEntry struct {
	Data      []byte
	CachedAt  time.Time
	ExpiresAt time.Time
	HitCount  int64
}

func NewTileProxyHandler() *TileProxyHandler {
	cacheDir := os.Getenv("CACHE_DIR")
	if cacheDir == "" {
		cacheDir = "./cache/tiles"
	}
	os.MkdirAll(cacheDir, 0755)

	cacheTTLHours := 24
	if ttl := os.Getenv("CACHE_TTL_HOURS"); ttl != "" {
		if hours, err := strconv.Atoi(ttl); err == nil {
			cacheTTLHours = hours
		}
	}

	handler := &TileProxyHandler{
		cacheDir:    cacheDir,
		cacheTTL:    time.Duration(cacheTTLHours) * time.Hour,
		memoryCache: make(map[string]*CacheEntry),
		client: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     30 * time.Second,
				DisableCompression:  false,
			},
		},
	}

	// Start cache cleanup routine
	go handler.startCacheCleanup()

	return handler
}

func (h *TileProxyHandler) ProxyCartoDB(c *gin.Context) {
	atomic.AddInt64(&h.requestCount, 1)

	style := c.Param("style")
	z := c.Param("z")
	x := c.Param("x")
	y := c.Param("y")

	// Validate style parameter
	validStyles := map[string]bool{
		"light_all":        true,
		"dark_all":         true,
		"light_nolabels":   true,
		"dark_nolabels":    true,
		"light_only_labels": true,
		"dark_only_labels":  true,
		"voyager":          true,
		"voyager_nolabels": true,
		"voyager_only_labels": true,
		"positron":         true,
		"positron_nolabels": true,
		"positron_only_labels": true,
		"dark_matter":      true,
		"dark_matter_nolabels": true,
		"dark_matter_only_labels": true,
	}

	if !validStyles[style] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid style parameter"})
		return
	}

	// Validate coordinates
	if !isValidCoordinate(z) || !isValidCoordinate(x) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid coordinates"})
		return
	}

	// Handle retina tiles
	isRetina := strings.HasSuffix(y, "@2x.png")
	if isRetina {
		y = strings.TrimSuffix(y, "@2x.png")
	} else {
		y = strings.TrimSuffix(y, ".png")
	}

	if !isValidCoordinate(y) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid y coordinate"})
		return
	}

	// Create cache key
	cacheKey := fmt.Sprintf("%s_%s_%s_%s", style, z, x, y)
	if isRetina {
		cacheKey += "_retina"
	}

	// Try memory cache first
	h.cacheMutex.RLock()
	if entry, exists := h.memoryCache[cacheKey]; exists && time.Now().Before(entry.ExpiresAt) {
		atomic.AddInt64(&entry.HitCount, 1)
		h.cacheMutex.RUnlock()
		atomic.AddInt64(&h.cacheHits, 1)
		h.serveCachedTile(c, entry.Data, true)
		return
	}
	h.cacheMutex.RUnlock()

	// Try file cache
	cacheFilePath := h.getCacheFilePath(cacheKey)
	if fileInfo, err := os.Stat(cacheFilePath); err == nil {
		if time.Since(fileInfo.ModTime()) < h.cacheTTL {
			if data, err := os.ReadFile(cacheFilePath); err == nil {
				// Update memory cache
				h.cacheMutex.Lock()
				h.memoryCache[cacheKey] = &CacheEntry{
					Data:      data,
					CachedAt:  fileInfo.ModTime(),
					ExpiresAt: fileInfo.ModTime().Add(h.cacheTTL),
					HitCount:  1,
				}
				h.cacheMutex.Unlock()

				atomic.AddInt64(&h.cacheHits, 1)
				h.serveCachedTile(c, data, true)
				return
			}
		}
	}

	// Cache miss - fetch from CartoDB
	atomic.AddInt64(&h.cacheMisses, 1)
	tileData, err := h.fetchTileFromCartoDB(style, z, x, y, isRetina)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("Failed to fetch tile: %v", err)})
		return
	}

	// Update statistics
	atomic.AddInt64(&h.totalBytes, int64(len(tileData)))

	// Cache the tile
	go h.cacheTile(cacheKey, cacheFilePath, tileData)

	// Serve the tile
	h.serveCachedTile(c, tileData, false)
}

func (h *TileProxyHandler) fetchTileFromCartoDB(style, z, x, y string, isRetina bool) ([]byte, error) {
	// Use subdomain rotation for load balancing
	subdomains := []string{"a", "b", "c", "d"}
	idx := atomic.AddUint32(&h.subdomainIdx, 1) % uint32(len(subdomains))
	subdomain := subdomains[idx]

	// Build URL
	var tileURL string
	if isRetina {
		tileURL = fmt.Sprintf("https://%s.basemaps.cartocdn.com/%s/%s/%s/%s@2x.png",
			subdomain, style, z, x, y)
	} else {
		tileURL = fmt.Sprintf("https://%s.basemaps.cartocdn.com/%s/%s/%s/%s.png",
			subdomain, style, z, x, y)
	}

	// Create request
	req, err := http.NewRequest("GET", tileURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %v", err)
	}

	// Set headers to avoid blocking
	req.Header.Set("User-Agent", "Go-Tiles-API/1.0")
	req.Header.Set("Accept", "image/png,image/*,*/*;q=0.8")
	req.Header.Set("Accept-Encoding", "gzip, deflate")

	// Make request
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch tile: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("CartoDB returned status: %d", resp.StatusCode)
	}

	// Read response
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %v", err)
	}

	return data, nil
}

func (h *TileProxyHandler) serveCachedTile(c *gin.Context, data []byte, fromCache bool) {
	c.Header("Content-Type", "image/png")
	c.Header("Cache-Control", "public, max-age=86400, immutable")
	c.Header("X-Cache", fmt.Sprintf("%v", fromCache))
	c.Header("X-Tiles-API", "1.0")
	c.Data(http.StatusOK, "image/png", data)
}

func (h *TileProxyHandler) cacheTile(cacheKey, filePath string, data []byte) {
	now := time.Now()
	expiresAt := now.Add(h.cacheTTL)

	// Update memory cache
	h.cacheMutex.Lock()
	h.memoryCache[cacheKey] = &CacheEntry{
		Data:      data,
		CachedAt:  now,
		ExpiresAt: expiresAt,
		HitCount:  0,
	}

	// Limit memory cache size
	maxMemoryCacheSize := 5000
	if envSize := os.Getenv("MAX_MEMORY_CACHE_SIZE"); envSize != "" {
		if size, err := strconv.Atoi(envSize); err == nil {
			maxMemoryCacheSize = size
		}
	}

	if len(h.memoryCache) > maxMemoryCacheSize {
		// Remove least recently used entries
		var oldestKey string
		var oldestTime time.Time = time.Now()

		for key, entry := range h.memoryCache {
			if entry.CachedAt.Before(oldestTime) {
				oldestTime = entry.CachedAt
				oldestKey = key
			}
		}

		if oldestKey != "" {
			delete(h.memoryCache, oldestKey)
		}
	}
	h.cacheMutex.Unlock()

	// Save to file cache
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err == nil {
		os.WriteFile(filePath, data, 0644)
	}
}

func (h *TileProxyHandler) getCacheFilePath(cacheKey string) string {
	hash := fmt.Sprintf("%x", md5.Sum([]byte(cacheKey)))
	return filepath.Join(h.cacheDir, hash[:2], hash[2:4], hash+".png")
}

func (h *TileProxyHandler) startCacheCleanup() {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for range ticker.C {
		h.cleanupCache()
	}
}

func (h *TileProxyHandler) cleanupCache() {
	now := time.Now()

	// Clean memory cache
	h.cacheMutex.Lock()
	for key, entry := range h.memoryCache {
		if now.After(entry.ExpiresAt) {
			delete(h.memoryCache, key)
		}
	}
	h.cacheMutex.Unlock()

	// Clean file cache
	filepath.Walk(h.cacheDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}

		if time.Since(info.ModTime()) > h.cacheTTL {
			os.Remove(path)
		}

		return nil
	})
}

func (h *TileProxyHandler) GetCacheStats(c *gin.Context) {
	h.cacheMutex.RLock()
	memoryCount := len(h.memoryCache)
	
	// Calculate top hit tiles
	type tileHit struct {
		key  string
		hits int64
	}
	var topHits []tileHit
	for key, entry := range h.memoryCache {
		topHits = append(topHits, tileHit{key: key, hits: entry.HitCount})
	}
	h.cacheMutex.RUnlock()

	// Count file cache entries
	fileCount := 0
	var totalFileSize int64
	filepath.Walk(h.cacheDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		fileCount++
		totalFileSize += info.Size()
		return nil
	})

	// Calculate cache hit ratio
	totalRequests := atomic.LoadInt64(&h.requestCount)
	cacheHits := atomic.LoadInt64(&h.cacheHits)
	cacheMisses := atomic.LoadInt64(&h.cacheMisses)
	hitRatio := float64(0)
	if totalRequests > 0 {
		hitRatio = float64(cacheHits) / float64(totalRequests) * 100
	}

	c.JSON(http.StatusOK, gin.H{
		"memory_cache": gin.H{
			"entries": memoryCount,
			"max_entries": 5000,
		},
		"file_cache": gin.H{
			"entries": fileCount,
			"total_size_mb": float64(totalFileSize) / 1024 / 1024,
		},
		"statistics": gin.H{
			"total_requests": totalRequests,
			"cache_hits": cacheHits,
			"cache_misses": cacheMisses,
			"hit_ratio_percent": hitRatio,
			"total_bytes_served": atomic.LoadInt64(&h.totalBytes),
		},
		"config": gin.H{
			"cache_ttl_hours": int(h.cacheTTL.Hours()),
			"cache_directory": h.cacheDir,
		},
	})
}

func (h *TileProxyHandler) ClearCache(c *gin.Context) {
	// Clear memory cache
	h.cacheMutex.Lock()
	h.memoryCache = make(map[string]*CacheEntry)
	h.cacheMutex.Unlock()

	// Clear file cache
	os.RemoveAll(h.cacheDir)
	os.MkdirAll(h.cacheDir, 0755)

	// Reset statistics
	atomic.StoreInt64(&h.requestCount, 0)
	atomic.StoreInt64(&h.cacheHits, 0)
	atomic.StoreInt64(&h.cacheMisses, 0)
	atomic.StoreInt64(&h.totalBytes, 0)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "Cache cleared successfully",
	})
}

func isValidCoordinate(coord string) bool {
	_, err := strconv.Atoi(coord)
	return err == nil
}
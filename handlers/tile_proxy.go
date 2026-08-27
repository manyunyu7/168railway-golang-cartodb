package handlers

import (
	"bytes"
	"crypto/md5"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

type TileProxyHandler struct {
	cacheDir       string
	tilesDir       string // Permanent tiles storage directory
	cacheTTL       time.Duration
	cacheRetention time.Duration // how long expired tiles are kept for stale fallback
	client         *http.Client
	railwayClient  *http.Client // Separate client for OpenRailwayMap (no compression)
	requestCount   int64
	cacheHits      int64
	cacheMisses    int64
	totalBytes     int64
	subdomainIdx   uint32
	// Request tracking for statistics
	tileHits sync.Map // map[string]*int64 - tracks hits per tile (z/x/y)
	zoomHits sync.Map // map[string]*int64 - tracks hits per zoom level
}

// CARTO answers with HTTP 200 and an "API KEY REQUIRED" watermark tile when it
// rate-limits us, so the status code alone can't tell a good tile from a bad
// one. These are the md5s of the placeholder variants seen in production; a
// body matching one of them is never cached and never served.
// Extend at runtime with WATERMARK_MD5=<hash>,<hash>.
var cartoWatermarkHashes = map[string]bool{
	"69bb34daaaad0186e92c64504bd01461": true, // "API KEY REQUIRED" — light bg
	"8b51f779c928eaff650e565aa322842a": true, // "API KEY REQUIRED" — grey-blue bg
	"2708e5543f51a7221d06a0b82006d486": true, // "API KEY REQUIRED" — green-grey bg
	"f27d9de7f80c13501f470595e327aa6d": true, // "Map data not yet available"
	"f594be285205bb51191b57b02df06007": true, // "API KEY REQUIRED" — dark_all
	"0434b598b6a4b3bf56bbc8c295046381": true, // "API KEY REQUIRED" — dark, abu
}

func init() {
	for _, h := range strings.Split(os.Getenv("WATERMARK_MD5"), ",") {
		if h = strings.TrimSpace(strings.ToLower(h)); h != "" {
			cartoWatermarkHashes[h] = true
		}
	}
}

// errWatermarkTile is retryable: another CARTO subdomain often serves the real
// tile even while one is throttling us.
var errWatermarkTile = fmt.Errorf("upstream returned a watermark/placeholder tile")

// Shape signatures of CARTO's placeholder tiles: a 16x16 map of "which cells
// contain ink", hashed. CARTO renders the same text over each style's own
// background colour, so an md5 of the raw bytes catches only one palette at a
// time (this bit us: the light variants were blocked while the dark ones sailed
// through). The ink layout is identical across every palette, so matching on
// shape catches present and future variants alike.
var watermarkShapes = map[string]bool{
	"9f9c7fc385b276ee0ba6a47bd9d855a8": true, // "API KEY REQUIRED"
	"e38178eab4e4abc7a95ddb964a14001d": true, // "Map data not yet available"
}

// watermarkShape reduces a tile to a palette-independent ink signature.
// Background is the most common colour; every pixel differing from it counts as
// ink; the 256x256 ink mask is boxed down to 16x16 so anti-aliasing noise and
// colour choices fall out. Returns "" when the tile can't be reduced.
func watermarkShape(data []byte) string {
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return ""
	}
	b := img.Bounds()
	if b.Dx() != 256 || b.Dy() != 256 {
		return ""
	}

	px := make([]uint64, 256*256)
	counts := make(map[uint64]int, 64)
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			r, g, bl, a := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			key := uint64(r>>8)<<24 | uint64(g>>8)<<16 | uint64(bl>>8)<<8 | uint64(a>>8)
			px[y*256+x] = key
			counts[key]++
		}
	}

	var bg uint64
	best := -1
	for k, n := range counts {
		if n > best {
			bg, best = k, n
		}
	}

	// 16x16 grid, each cell 16x16 pixels; a cell is "inked" when >6% of it
	// differs from the background — the same threshold used to derive the
	// reference signatures.
	var bits [256]byte
	for cy := 0; cy < 16; cy++ {
		for cx := 0; cx < 16; cx++ {
			ink := 0
			for y := cy * 16; y < cy*16+16; y++ {
				for x := cx * 16; x < cx*16+16; x++ {
					if px[y*256+x] != bg {
						ink++
					}
				}
			}
			if ink*100 > 256*6 {
				bits[cy*16+cx] = '1'
			} else {
				bits[cy*16+cx] = '0'
			}
		}
	}
	return fmt.Sprintf("%x", md5.Sum(bits[:]))
}

// isWatermarkTile only inspects small bodies — every known placeholder is under
// 4 KB, while real tiles with content are bigger, so this costs nothing on the
// hot path.
func isWatermarkTile(data []byte) bool {
	if len(data) == 0 || len(data) > 4096 {
		return false
	}
	if cartoWatermarkHashes[fmt.Sprintf("%x", md5.Sum(data))] {
		return true
	}
	return watermarkShapes[watermarkShape(data)]
}

func NewTileProxyHandler() *TileProxyHandler {
	cacheDir := os.Getenv("CACHE_DIR")
	if cacheDir == "" {
		cacheDir = "./cache/tiles"
	}
	os.MkdirAll(cacheDir, 0755)

	// Permanent tiles storage directory
	tilesDir := os.Getenv("TILES_DIR")
	if tilesDir == "" {
		tilesDir = "./tiles"
	}
	os.MkdirAll(tilesDir, 0755)

	cacheTTLHours := 24
	if ttl := os.Getenv("CACHE_TTL_HOURS"); ttl != "" {
		if hours, err := strconv.Atoi(ttl); err == nil {
			cacheTTLHours = hours
		}
	}

	// Expired tiles are not deleted right away — they are the fallback when
	// upstream throttles us. Defaults to 90 days.
	cacheRetentionHours := 2160
	if r := os.Getenv("CACHE_RETENTION_HOURS"); r != "" {
		if hours, err := strconv.Atoi(r); err == nil {
			cacheRetentionHours = hours
		}
	}
	if cacheRetentionHours < cacheTTLHours {
		cacheRetentionHours = cacheTTLHours
	}

	handler := &TileProxyHandler{
		cacheDir:       cacheDir,
		tilesDir:       tilesDir,
		cacheTTL:       time.Duration(cacheTTLHours) * time.Hour,
		cacheRetention: time.Duration(cacheRetentionHours) * time.Hour,
		client: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     30 * time.Second,
				DisableCompression:  false,
			},
		},
		railwayClient: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     30 * time.Second,
				DisableCompression:  true, // OpenRailwayMap blocks Accept-Encoding header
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
		"light_all":               true,
		"dark_all":                true,
		"light_nolabels":          true,
		"dark_nolabels":           true,
		"light_only_labels":       true,
		"dark_only_labels":        true,
		"voyager":                 true,
		"voyager_nolabels":        true,
		"voyager_only_labels":     true,
		"positron":                true,
		"positron_nolabels":       true,
		"positron_only_labels":    true,
		"dark_matter":             true,
		"dark_matter_nolabels":    true,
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

	// Try file cache
	cacheFilePath := h.getCacheFilePath(cacheKey)
	if fileInfo, err := os.Stat(cacheFilePath); err == nil {
		if time.Since(fileInfo.ModTime()) < h.cacheTTL {
			if data, err := os.ReadFile(cacheFilePath); err == nil {
				atomic.AddInt64(&h.cacheHits, 1)
				h.serveCachedTile(c, data, true)
				return
			}
		}
	}

	// Cache miss - fetch from CartoDB. A watermark answer is retried against the
	// other subdomains before giving up: throttling is usually per-edge.
	atomic.AddInt64(&h.cacheMisses, 1)
	var tileData []byte
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		tileData, err = h.fetchTileFromCartoDB(style, z, x, y, isRetina)
		if err != errWatermarkTile {
			break
		}
	}
	if err != nil {
		// Prefer a stale-but-real tile over a placeholder. The cleanup job keeps
		// expired tiles around precisely for this.
		if stale, sErr := os.ReadFile(cacheFilePath); sErr == nil && len(stale) > 0 && !isWatermarkTile(stale) {
			atomic.AddInt64(&h.cacheHits, 1)
			h.serveCachedTile(c, stale, true)
			return
		}
		// Nothing usable: an empty 204 leaves a blank square the basemap can live
		// with, and no-store keeps the browser from pinning the failure.
		c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
		c.Status(http.StatusNoContent)
		return
	}

	// Update statistics
	atomic.AddInt64(&h.totalBytes, int64(len(tileData)))

	// Cache the tile to disk
	go h.cacheTile(cacheFilePath, tileData)

	// Serve the tile
	h.serveCachedTile(c, tileData, false)
}

func (h *TileProxyHandler) fetchTileFromCartoDB(style, z, x, y string, isRetina bool) ([]byte, error) {
	// CARTO serves the Voyager family from a /rastertiles/ prefix while
	// positron/dark sit at the root. Callers pass the plain style name.
	if strings.HasPrefix(style, "voyager") {
		style = "rastertiles/" + style
	}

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

	if isWatermarkTile(data) {
		return nil, errWatermarkTile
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

func (h *TileProxyHandler) cacheTile(filePath string, data []byte) {
	// Save to file cache only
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
	// Clean file cache only
	filepath.Walk(h.cacheDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}

		if time.Since(info.ModTime()) > h.cacheRetention {
			os.Remove(path)
		}

		return nil
	})
}

func (h *TileProxyHandler) GetCacheStats(c *gin.Context) {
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
		"file_cache": gin.H{
			"entries":       fileCount,
			"total_size_mb": float64(totalFileSize) / 1024 / 1024,
		},
		"statistics": gin.H{
			"total_requests":     totalRequests,
			"cache_hits":         cacheHits,
			"cache_misses":       cacheMisses,
			"hit_ratio_percent":  hitRatio,
			"total_bytes_served": atomic.LoadInt64(&h.totalBytes),
		},
		"config": gin.H{
			"cache_ttl_hours": int(h.cacheTTL.Hours()),
			"cache_directory": h.cacheDir,
			"cache_type":      "ssd_only",
		},
	})
}

func (h *TileProxyHandler) ClearCache(c *gin.Context) {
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

// incrementHitCounter efficiently increments a counter in sync.Map
func (h *TileProxyHandler) incrementHitCounter(m *sync.Map, key string) {
	if val, ok := m.Load(key); ok {
		atomic.AddInt64(val.(*int64), 1)
	} else {
		newVal := new(int64)
		*newVal = 1
		if actual, loaded := m.LoadOrStore(key, newVal); loaded {
			atomic.AddInt64(actual.(*int64), 1)
		}
	}
}

// TileInfo represents information about a stored tile
type TileInfo struct {
	Path        string `json:"path"`
	URL         string `json:"url"`
	OriginalURL string `json:"original_url"`
	Z           string `json:"z"`
	X           string `json:"x"`
	Y           string `json:"y"`
	Size        int64  `json:"size_bytes"`
	Modified    string `json:"modified"`
}

// TileHitInfo represents hit statistics for a tile
type TileHitInfo struct {
	TileKey     string `json:"tile"`
	URL         string `json:"url"`
	OriginalURL string `json:"original_url"`
	Hits        int64  `json:"hits"`
}

// GetRequestStats returns statistics about most requested tiles
func (h *TileProxyHandler) GetRequestStats(c *gin.Context) {
	baseURL := c.Request.Host
	scheme := "http"
	if c.Request.TLS != nil {
		scheme = "https"
	}
	if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	}

	// Collect tile hits
	var tileHits []TileHitInfo
	h.tileHits.Range(func(key, value interface{}) bool {
		tileKey := key.(string)
		hits := atomic.LoadInt64(value.(*int64))
		parts := strings.Split(tileKey, "/")
		if len(parts) == 3 {
			tileHits = append(tileHits, TileHitInfo{
				TileKey:     tileKey,
				URL:         fmt.Sprintf("%s://%s/railway/%s.png", scheme, baseURL, tileKey),
				OriginalURL: fmt.Sprintf("https://a.tiles.openrailwaymap.org/standard/%s.png", tileKey),
				Hits:        hits,
			})
		}
		return true
	})

	// Sort by hits descending
	sort.Slice(tileHits, func(i, j int) bool {
		return tileHits[i].Hits > tileHits[j].Hits
	})

	// Get top 100 most requested
	topTiles := tileHits
	if len(topTiles) > 100 {
		topTiles = topTiles[:100]
	}

	// Collect zoom level stats
	zoomStats := make(map[string]int64)
	var totalHits int64
	h.zoomHits.Range(func(key, value interface{}) bool {
		z := key.(string)
		hits := atomic.LoadInt64(value.(*int64))
		zoomStats[z] = hits
		totalHits += hits
		return true
	})

	c.JSON(http.StatusOK, gin.H{
		"top_requested_tiles":    topTiles,
		"requests_by_zoom":       zoomStats,
		"total_tile_requests":    totalHits,
		"unique_tiles_requested": len(tileHits),
	})
}

// ListStoredTiles returns a list of all permanently stored tiles
func (h *TileProxyHandler) ListStoredTiles(c *gin.Context) {
	baseURL := c.Request.Host
	scheme := "http"
	if c.Request.TLS != nil {
		scheme = "https"
	}
	// Check for X-Forwarded-Proto header
	if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	}

	var tiles []TileInfo
	var totalSize int64
	tileCount := 0

	railwayDir := filepath.Join(h.tilesDir, "openrailwaymap")
	filepath.Walk(railwayDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}

		if !strings.HasSuffix(path, ".png") {
			return nil
		}

		// Parse z/x/y from path
		relPath, _ := filepath.Rel(railwayDir, path)
		parts := strings.Split(relPath, string(filepath.Separator))
		if len(parts) != 3 {
			return nil
		}

		z := parts[0]
		x := parts[1]
		y := strings.TrimSuffix(parts[2], ".png")

		tileCount++
		totalSize += info.Size()

		tiles = append(tiles, TileInfo{
			Path:        relPath,
			URL:         fmt.Sprintf("%s://%s/railway/%s/%s/%s.png", scheme, baseURL, z, x, y),
			OriginalURL: fmt.Sprintf("https://a.tiles.openrailwaymap.org/standard/%s/%s/%s.png", z, x, y),
			Z:           z,
			X:           x,
			Y:           y,
			Size:        info.Size(),
			Modified:    info.ModTime().Format(time.RFC3339),
		})

		return nil
	})

	// Group by zoom level for stats
	zoomStats := make(map[string]int)
	for _, tile := range tiles {
		zoomStats[tile.Z]++
	}

	c.JSON(http.StatusOK, gin.H{
		"tiles": tiles,
		"stats": gin.H{
			"total_tiles":      tileCount,
			"total_size_bytes": totalSize,
			"total_size_mb":    float64(totalSize) / 1024 / 1024,
			"tiles_by_zoom":    zoomStats,
			"storage_dir":      railwayDir,
		},
	})
}

// Valid OpenRailwayMap styles
var validRailwayStyles = map[string]bool{
	"standard":        true,
	"maxspeed":        true,
	"signals":         true,
	"electrification": true,
}

// ProxyOpenRailwayMapSmart handles OpenRailwayMap tile requests with automatic style detection
// Supports both /railway/{z}/{x}/{y} and /railway/{style}/{z}/{x}/{y}
func (h *TileProxyHandler) ProxyOpenRailwayMapSmart(c *gin.Context) {
	p1 := c.Param("p1")
	p2 := c.Param("p2")
	p3 := c.Param("p3")
	p4 := c.Param("p4")

	var style, z, x, y string

	// Check if p1 is a style name or a z coordinate
	if validRailwayStyles[p1] {
		// /railway/{style}/{z}/{x}/{y}
		style = p1
		z = p2
		x = p3
		y = p4
	} else {
		// /railway/{z}/{x}/{y}
		style = "standard"
		z = p1
		x = p2
		y = p3
	}

	h.proxyOpenRailwayMapWithParams(c, style, z, x, y)
}

// ProxyOpenRailwayMap handles OpenRailwayMap tile requests (legacy, kept for compatibility)
func (h *TileProxyHandler) ProxyOpenRailwayMap(c *gin.Context) {
	h.proxyOpenRailwayMapWithParams(c, "standard", c.Param("z"), c.Param("x"), c.Param("y"))
}

// proxyOpenRailwayMapWithParams handles the actual proxy logic for OpenRailwayMap
func (h *TileProxyHandler) proxyOpenRailwayMapWithParams(c *gin.Context, style, z, x, y string) {
	atomic.AddInt64(&h.requestCount, 1)

	// Validate coordinates
	if !isValidCoordinate(z) || !isValidCoordinate(x) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid coordinates"})
		return
	}

	// Handle .png extension
	y = strings.TrimSuffix(y, ".png")

	if !isValidCoordinate(y) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid y coordinate"})
		return
	}

	// Track request statistics (efficient, lock-free)
	tileKey := fmt.Sprintf("%s/%s/%s/%s", style, z, x, y)
	h.incrementHitCounter(&h.tileHits, tileKey)
	h.incrementHitCounter(&h.zoomHits, z)

	// Check permanent tiles storage first (no TTL - permanent)
	tilePath := h.getRailwayTilePath(style, z, x, y)
	if data, err := os.ReadFile(tilePath); err == nil {
		atomic.AddInt64(&h.cacheHits, 1)
		h.serveCachedTile(c, data, true)
		return
	}

	// Backwards compatibility: check old path for standard tiles
	if style == "standard" {
		oldTilePath := filepath.Join(h.tilesDir, "openrailwaymap", z, x, y+".png")
		if data, err := os.ReadFile(oldTilePath); err == nil {
			atomic.AddInt64(&h.cacheHits, 1)
			h.serveCachedTile(c, data, true)
			return
		}
	}

	// Not in permanent storage - fetch from OpenRailwayMap
	atomic.AddInt64(&h.cacheMisses, 1)
	tileData, err := h.fetchTileFromOpenRailwayMap(style, z, x, y)
	if err != nil {
		// The permanent-storage read above already missed, so the only remaining
		// option is an empty tile — the rail overlay simply doesn't draw there.
		h.serveStaleOrEmpty(c, tilePath, false)
		return
	}

	// Update statistics
	atomic.AddInt64(&h.totalBytes, int64(len(tileData)))

	// Save tile to permanent storage
	go h.saveRailwayTile(tilePath, tileData)

	// Serve the tile
	h.serveCachedTile(c, tileData, false)
}

// getRailwayTilePath returns the permanent storage path for a railway tile
func (h *TileProxyHandler) getRailwayTilePath(style, z, x, y string) string {
	return filepath.Join(h.tilesDir, "openrailwaymap", style, z, x, y+".png")
}

// saveRailwayTile saves a tile to permanent storage
func (h *TileProxyHandler) saveRailwayTile(tilePath string, data []byte) {
	if err := os.MkdirAll(filepath.Dir(tilePath), 0755); err == nil {
		os.WriteFile(tilePath, data, 0644)
	}
}

// serveStaleOrEmpty is the shared failure path for every upstream: prefer a
// stale-but-real tile over an error, and when there isn't one, answer 204 so
// the map shows a gap instead of a broken image — and so the browser doesn't
// pin the failure. CARTO has its own copy of this inline because it also has to
// screen the stale copy for watermarks.
func (h *TileProxyHandler) serveStaleOrEmpty(c *gin.Context, cacheFilePath string, jpeg bool) {
	if stale, err := os.ReadFile(cacheFilePath); err == nil && len(stale) > 0 {
		atomic.AddInt64(&h.cacheHits, 1)
		if jpeg {
			h.serveArcGISTile(c, stale, true)
		} else {
			h.serveCachedTile(c, stale, true)
		}
		return
	}
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
	c.Status(http.StatusNoContent)
}

// ProxyOSM handles OpenStreetMap tile requests
func (h *TileProxyHandler) ProxyOSM(c *gin.Context) {
	atomic.AddInt64(&h.requestCount, 1)

	z := c.Param("z")
	x := c.Param("x")
	y := c.Param("y")

	// Validate coordinates
	if !isValidCoordinate(z) || !isValidCoordinate(x) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid coordinates"})
		return
	}

	// Handle .png extension
	y = strings.TrimSuffix(y, ".png")

	if !isValidCoordinate(y) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid y coordinate"})
		return
	}

	// Create cache key
	cacheKey := fmt.Sprintf("osm_%s_%s_%s", z, x, y)

	// Try file cache
	cacheFilePath := h.getCacheFilePath(cacheKey)
	if fileInfo, err := os.Stat(cacheFilePath); err == nil {
		if time.Since(fileInfo.ModTime()) < h.cacheTTL {
			if data, err := os.ReadFile(cacheFilePath); err == nil {
				atomic.AddInt64(&h.cacheHits, 1)
				h.serveCachedTile(c, data, true)
				return
			}
		}
	}

	// Cache miss - fetch from OSM
	atomic.AddInt64(&h.cacheMisses, 1)
	tileData, err := h.fetchTileFromOSM(z, x, y)
	if err != nil {
		h.serveStaleOrEmpty(c, cacheFilePath, false)
		return
	}

	// Update statistics
	atomic.AddInt64(&h.totalBytes, int64(len(tileData)))

	// Cache the tile to disk
	go h.cacheTile(cacheFilePath, tileData)

	// Serve the tile
	h.serveCachedTile(c, tileData, false)
}

func (h *TileProxyHandler) fetchTileFromOSM(z, x, y string) ([]byte, error) {
	// Use subdomain rotation for load balancing
	subdomains := []string{"a", "b", "c"}
	idx := atomic.AddUint32(&h.subdomainIdx, 1) % uint32(len(subdomains))
	subdomain := subdomains[idx]

	tileURL := fmt.Sprintf("https://%s.tile.openstreetmap.org/%s/%s/%s.png",
		subdomain, z, x, y)

	// Create request
	req, err := http.NewRequest("GET", tileURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %v", err)
	}

	// Set headers - OSM requires proper User-Agent
	req.Header.Set("User-Agent", "Go-Tiles-API/1.0 (tile proxy service)")
	req.Header.Set("Accept", "image/png,image/*,*/*;q=0.8")
	req.Header.Set("Accept-Encoding", "gzip, deflate")

	// Make request
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch tile: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OSM returned status: %d", resp.StatusCode)
	}

	// Read response
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %v", err)
	}

	return data, nil
}

// ProxyTopo handles OpenTopoMap tile requests. OpenTopoMap is a small
// volunteer-run service with a strict fair-use policy, so proxying it behind
// our cache is the polite way to use it at our traffic.
func (h *TileProxyHandler) ProxyTopo(c *gin.Context) {
	atomic.AddInt64(&h.requestCount, 1)

	z := c.Param("z")
	x := c.Param("x")
	y := c.Param("y")

	if !isValidCoordinate(z) || !isValidCoordinate(x) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid coordinates"})
		return
	}

	y = strings.TrimSuffix(y, ".png")

	if !isValidCoordinate(y) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid y coordinate"})
		return
	}

	cacheKey := fmt.Sprintf("topo_%s_%s_%s", z, x, y)
	cacheFilePath := h.getCacheFilePath(cacheKey)
	if fileInfo, err := os.Stat(cacheFilePath); err == nil {
		if time.Since(fileInfo.ModTime()) < h.cacheTTL {
			if data, err := os.ReadFile(cacheFilePath); err == nil {
				atomic.AddInt64(&h.cacheHits, 1)
				h.serveCachedTile(c, data, true)
				return
			}
		}
	}

	atomic.AddInt64(&h.cacheMisses, 1)
	tileData, err := h.fetchTileFromTopo(z, x, y)
	if err != nil {
		h.serveStaleOrEmpty(c, cacheFilePath, false)
		return
	}

	atomic.AddInt64(&h.totalBytes, int64(len(tileData)))
	go h.cacheTile(cacheFilePath, tileData)
	h.serveCachedTile(c, tileData, false)
}

func (h *TileProxyHandler) fetchTileFromTopo(z, x, y string) ([]byte, error) {
	subdomains := []string{"a", "b", "c"}
	idx := atomic.AddUint32(&h.subdomainIdx, 1) % uint32(len(subdomains))
	subdomain := subdomains[idx]

	tileURL := fmt.Sprintf("https://%s.tile.opentopomap.org/%s/%s/%s.png",
		subdomain, z, x, y)

	req, err := http.NewRequest("GET", tileURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %v", err)
	}

	// OpenTopoMap, like OSM, rejects requests without an identifying User-Agent.
	req.Header.Set("User-Agent", "Go-Tiles-API/1.0 (tile proxy service; 168railway.com)")
	req.Header.Set("Accept", "image/png,image/*,*/*;q=0.8")
	req.Header.Set("Accept-Encoding", "gzip, deflate")

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch tile: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenTopoMap returned status: %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %v", err)
	}

	return data, nil
}

// ProxyArcGIS handles ArcGIS World Imagery (satellite) tile requests
func (h *TileProxyHandler) ProxyArcGIS(c *gin.Context) {
	atomic.AddInt64(&h.requestCount, 1)

	z := c.Param("z")
	x := c.Param("x")
	y := c.Param("y")

	// Validate coordinates
	if !isValidCoordinate(z) || !isValidCoordinate(x) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid coordinates"})
		return
	}

	// Handle file extensions
	y = strings.TrimSuffix(y, ".png")
	y = strings.TrimSuffix(y, ".jpg")
	y = strings.TrimSuffix(y, ".jpeg")

	if !isValidCoordinate(y) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid y coordinate"})
		return
	}

	// Create cache key
	cacheKey := fmt.Sprintf("arcgis_%s_%s_%s", z, x, y)

	// Try file cache
	cacheFilePath := h.getCacheFilePath(cacheKey)
	if fileInfo, err := os.Stat(cacheFilePath); err == nil {
		if time.Since(fileInfo.ModTime()) < h.cacheTTL {
			if data, err := os.ReadFile(cacheFilePath); err == nil {
				atomic.AddInt64(&h.cacheHits, 1)
				h.serveArcGISTile(c, data, true)
				return
			}
		}
	}

	// Cache miss - fetch from ArcGIS
	atomic.AddInt64(&h.cacheMisses, 1)
	tileData, err := h.fetchTileFromArcGIS(z, x, y)
	if err != nil {
		h.serveStaleOrEmpty(c, cacheFilePath, true)
		return
	}

	// Update statistics
	atomic.AddInt64(&h.totalBytes, int64(len(tileData)))

	// Cache the tile to disk
	go h.cacheTile(cacheFilePath, tileData)

	// Serve the tile
	h.serveArcGISTile(c, tileData, false)
}

func (h *TileProxyHandler) fetchTileFromArcGIS(z, x, y string) ([]byte, error) {
	// ArcGIS World Imagery uses z/y/x order (not z/x/y)
	tileURL := fmt.Sprintf("https://server.arcgisonline.com/ArcGIS/rest/services/World_Imagery/MapServer/tile/%s/%s/%s",
		z, y, x)

	// Create request
	req, err := http.NewRequest("GET", tileURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %v", err)
	}

	// Set headers
	req.Header.Set("User-Agent", "Go-Tiles-API/1.0")
	req.Header.Set("Accept", "image/jpeg,image/png,image/*,*/*;q=0.8")
	req.Header.Set("Accept-Encoding", "gzip, deflate")

	// Make request
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch tile: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ArcGIS returned status: %d", resp.StatusCode)
	}

	// Read response
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %v", err)
	}

	return data, nil
}

func (h *TileProxyHandler) serveArcGISTile(c *gin.Context, data []byte, fromCache bool) {
	c.Header("Content-Type", "image/jpeg")
	c.Header("Cache-Control", "public, max-age=86400, immutable")
	c.Header("X-Cache", fmt.Sprintf("%v", fromCache))
	c.Header("X-Tiles-API", "1.0")
	c.Data(http.StatusOK, "image/jpeg", data)
}

func (h *TileProxyHandler) fetchTileFromOpenRailwayMap(style, z, x, y string) ([]byte, error) {
	// Use subdomain rotation for load balancing
	subdomains := []string{"a", "b", "c"}
	idx := atomic.AddUint32(&h.subdomainIdx, 1) % uint32(len(subdomains))
	subdomain := subdomains[idx]

	// Build URL
	tileURL := fmt.Sprintf("https://%s.tiles.openrailwaymap.org/%s/%s/%s/%s.png",
		subdomain, style, z, x, y)

	// Create request
	req, err := http.NewRequest("GET", tileURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %v", err)
	}

	// Set headers - OpenRailwayMap requires proper browser headers including Referer
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Referer", "https://www.openrailwaymap.org/")
	req.Header.Set("Accept", "image/webp,image/apng,image/*,*/*;q=0.8")

	// Make request using railwayClient (has DisableCompression=true)
	resp, err := h.railwayClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch tile: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenRailwayMap returned status: %d", resp.StatusCode)
	}

	// Read response
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %v", err)
	}

	return data, nil
}

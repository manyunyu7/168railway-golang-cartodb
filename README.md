# Go Tiles API

High-performance map tiles proxy service for CartoDB base maps with intelligent caching.

## Features

- **CartoDB Tile Proxy**: Supports multiple CartoDB base map styles
- **Intelligent Caching**: Memory + file system caching with configurable TTL
- **High Performance**: Concurrent requests, subdomain rotation, connection pooling
- **Retina Support**: @2x high-DPI tiles
- **Cache Statistics**: Detailed analytics and performance metrics
- **CORS Enabled**: Cross-origin requests supported

## Supported Map Styles

- `light_all` / `dark_all` - Standard base maps
- `light_nolabels` / `dark_nolabels` - Maps without labels
- `light_only_labels` / `dark_only_labels` - Labels only
- `voyager` / `voyager_nolabels` / `voyager_only_labels` - Voyager style
- `positron` / `positron_nolabels` / `positron_only_labels` - Positron style
- `dark_matter` / `dark_matter_nolabels` / `dark_matter_only_labels` - Dark Matter style

## API Endpoints

### Map Tiles
```
GET /tiles/{style}/{z}/{x}/{y}
GET /cartodb/{style}/{z}/{x}/{y}  # Alternative path
GET /{style}/{z}/{x}/{y}          # Direct path
```

**Example:**
```
https://tiles.trainradar35.com/tiles/light_all/10/512/384.png
https://tiles.trainradar35.com/tiles/dark_all/12/1024/768@2x.png
```

### Service Endpoints
```
GET /health              # Health check
GET /stats               # Cache statistics
GET /cache/clear         # Clear cache (admin)
```

## Deployment

### 1. Build the Service
```bash
cd /var/www/go-tiles-api
go mod tidy
go build -o go-tiles-api cmd/main.go
```

### 2. Set Permissions
```bash
sudo chown -R www-data:www-data /var/www/go-tiles-api
sudo chmod +x /var/www/go-tiles-api/go-tiles-api
```

### 3. Enable and Start Service
```bash
sudo systemctl daemon-reload
sudo systemctl enable go-tiles-api
sudo systemctl start go-tiles-api
```

### 4. Check Status
```bash
sudo systemctl status go-tiles-api
curl http://localhost:8081/health
```

### 5. Configure Nginx Proxy

Add to your Nginx configuration:

```nginx
server {
    listen 80;
    server_name tiles.trainradar35.com;
    
    # Redirect to HTTPS
    return 301 https://$server_name$request_uri;
}

server {
    listen 443 ssl http2;
    server_name tiles.trainradar35.com;
    
    # SSL Configuration (use your existing SSL setup)
    ssl_certificate /path/to/your/ssl/cert.pem;
    ssl_certificate_key /path/to/your/ssl/key.pem;
    
    # Proxy to Go service
    location / {
        proxy_pass http://127.0.0.1:8081;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection 'upgrade';
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_cache_bypass $http_upgrade;
        
        # Cache tiles for performance
        proxy_cache_valid 200 1d;
        add_header X-Proxy-Cache $upstream_cache_status;
    }
}
```

Then reload Nginx:
```bash
sudo nginx -t
sudo systemctl reload nginx
```

## Configuration

Environment variables in `/var/www/go-tiles-api/.env`:

```bash
# Server
PORT=8081
GIN_MODE=release

# Cache
CACHE_DIR=/var/www/go-tiles-api/cache/tiles
CACHE_TTL_HOURS=24
MAX_MEMORY_CACHE_SIZE=5000
```

## Monitoring

### View Logs
```bash
sudo journalctl -u go-tiles-api -f
```

### Cache Statistics
```bash
curl https://tiles.trainradar35.com/stats
```

### Performance Testing
```bash
# Test tile endpoint
curl -I "https://tiles.trainradar35.com/tiles/light_all/10/512/384.png"

# Load test with multiple requests
for i in {1..100}; do
    curl -s "https://tiles.trainradar35.com/tiles/light_all/10/512/384.png" > /dev/null &
done
wait
```

## Maintenance

### Update Deployment
```bash
cd /var/www/go-tiles-api
git pull
go build -o go-tiles-api cmd/main.go
sudo systemctl restart go-tiles-api
sudo systemctl status go-tiles-api
```

### Clear Cache
```bash
curl -X GET "https://tiles.trainradar35.com/cache/clear"
```

### Monitor Disk Usage
```bash
du -sh /var/www/go-tiles-api/cache/tiles/
```

## Integration

Replace direct CartoDB URLs in your frontend:

**Before:**
```javascript
const tileUrl = 'https://{s}.basemaps.cartocdn.com/light_all/{z}/{x}/{y}.png';
```

**After:**
```javascript
const tileUrl = 'https://tiles.trainradar35.com/tiles/light_all/{z}/{x}/{y}.png';
```

## Troubleshooting

### Service Won't Start
```bash
sudo journalctl -u go-tiles-api --no-pager
```

### Permission Issues
```bash
sudo chown -R www-data:www-data /var/www/go-tiles-api
sudo chmod +x /var/www/go-tiles-api/go-tiles-api
```

### Port Already in Use
```bash
sudo netstat -tulpn | grep :8081
sudo systemctl stop go-tiles-api
```

### High Memory Usage
```bash
# Reduce cache size in .env
MAX_MEMORY_CACHE_SIZE=1000
sudo systemctl restart go-tiles-api
```
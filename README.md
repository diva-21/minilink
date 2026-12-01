# MiniLink 🔗

A lightweight URL shortener built with **Go, Gin, PostgreSQL, and Redis**. Supports Base62 URL shortening, fast redirects with Redis caching.

## Tech Stack

- **Backend:** Go, Gin
- **Database:** PostgreSQL (pgx/v5)
- **Cache:** Redis
- **Infrastructure:** Docker, Docker Compose

## Features

- Generate short URLs using Base62 encoding.
- Redirect short URLs to original destinations.
- Redis cache-aside caching for faster lookups.
- Track URL clicks in PostgreSQL.
- Delete shortened URLs with Redis cache invalidation.
- Health check endpoint.

## Getting Started

### Prerequisites

- Go
- Docker & Docker Compose
- Make (optional)

Clone the repository:

```bash
git clone https://github.com/YOUR_USERNAME/minilink.git
cd minilink
```

Configure your `.env` file:

```env
POSTGRES_USER=minilink
POSTGRES_PASSWORD=your_password
POSTGRES_DB=minilink
POSTGRES_PORT=5432

REDIS_PORT=6379
REDIS_ADDR=localhost:6379
REDIS_PASSWORD=
```

### Option 1: Using Make

```bash
make dev
```

### Option 2: Using Docker Compose + Go

Start the dependencies:

```bash
docker compose up -d
```

Run the application:

```bash
go mod download
go run .
```

The API runs at `http://localhost:8080`.

## API Endpoints

| Method | Endpoint | Description |
|---|---|---|
| GET | `/health` | Health check |
| POST | `/api/create` | Create a short URL |
| GET | `/:code` | Redirect to original URL |
| DELETE | `/api/urls/:code` | Delete a short URL |

### Example: Create a Short URL

```bash
curl -X POST http://localhost:8080/api/create \
  -H "Content-Type: application/json" \
  -d '{"original_url":"https://google.com"}'
```

## Roadmap

- Redis-based rate limiting.
- URL analytics and statistics.
- Improved testing and observability.

## License

Not yet specified.
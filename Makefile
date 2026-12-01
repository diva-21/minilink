.PHONY: up run dev down logs redis-cli

up:
	docker compose up -d

run:
	go run .

dev: up run

down:
	docker compose down

logs:
	docker compose logs -f postgres redis

redis-cli:
	docker exec -it minilink-redis redis-cli


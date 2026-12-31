.PHONY: test test-backend test-frontend build-frontend run-server run-eval clean

test: test-backend test-frontend

test-backend:
	cd backend && go test -v -race ./...

test-frontend:
	cd frontend && pnpm test

build-frontend:
	cd frontend && pnpm build
	rm -rf backend/web/dist/*
	cp -r frontend/dist/* backend/web/dist/

run-server:
	cd backend && go run ./cmd/server

run-eval:
	cd backend && go run ./cmd/eval

clean:
	rm -rf backend/bin frontend/dist data/*.db

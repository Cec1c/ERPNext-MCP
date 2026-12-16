FROM golang:1.26-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/erpnext-mcp ./cmd/erpnext-mcp

FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /app
COPY --from=builder /out/erpnext-mcp /usr/local/bin/erpnext-mcp

ENV ERPNEXT_STATE_DIR=/state \
    MCP_HOST=0.0.0.0 \
    MCP_PORT=8080

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/erpnext-mcp"]

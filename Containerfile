# Multi-stage static Go build for ilnmors-mcp (distroless, zero shell/libc)
FROM docker.io/library/golang:1.27 AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ilnmors-mcp ./cmd/ilnmors-mcp \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ilnmors-mcp-healthcheck ./cmd/ilnmors-mcp-healthcheck \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ilnmors-mcp-import-key ./cmd/ilnmors-mcp-import-key \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ilnmors-mcp-file ./cmd/ilnmors-mcp-file

FROM gcr.io/distroless/static-debian12

ENV PATH="/usr/local/bin" \
    ILNMORS_MCP_HOST="0.0.0.0" \
    ILNMORS_MCP_PORT="8090"

COPY --from=builder /out/ilnmors-mcp /usr/local/bin/ilnmors-mcp
COPY --from=builder /out/ilnmors-mcp-healthcheck /usr/local/bin/ilnmors-mcp-healthcheck
COPY --from=builder /out/ilnmors-mcp-import-key /usr/local/bin/ilnmors-mcp-import-key
COPY --from=builder /out/ilnmors-mcp-file /usr/local/bin/ilnmors-mcp-file

USER 1000:1000
EXPOSE 8090 8091

ENTRYPOINT ["/usr/local/bin/ilnmors-mcp"]

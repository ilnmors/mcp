FROM docker.io/library/python:3.13-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1 \
    ILNMORS_MCP_HOST=0.0.0.0 \
    ILNMORS_MCP_PORT=8090

RUN groupadd --gid 1000 mcp \
    && useradd --uid 1000 --gid 1000 --create-home --shell /usr/sbin/nologin mcp

WORKDIR /app
COPY pyproject.toml README.md ./
COPY src ./src

RUN pip install --no-cache-dir .

USER 1000:1000
EXPOSE 8090 8091

CMD ["ilnmors-mcp"]

FROM node:24-alpine AS frontend
WORKDIR /src/frontend
COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci
COPY frontend/ ./
RUN npm run build

FROM golang:1.26-alpine AS backend
WORKDIR /src/backend
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend/ ./
COPY --from=frontend /src/backend/dist/ ./dist/
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /out/tinyvisor .

FROM alpine:3.22
RUN apk add --no-cache bash ca-certificates tini tmux \
    && addgroup -g 10001 tinyvisor \
    && adduser -D -u 10001 -G tinyvisor tinyvisor \
    && mkdir /data \
    && chown tinyvisor:tinyvisor /data
COPY --from=backend /out/tinyvisor /usr/local/bin/tinyvisor
WORKDIR /data
USER tinyvisor
EXPOSE 7891
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/tinyvisor"]
CMD ["-container"]

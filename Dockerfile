# Builds the server into a small image that runs as a non-root user. Used by deploy/compose.yaml.
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/tower ./cmd/tower

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/tower /tower
ENTRYPOINT ["/tower"]

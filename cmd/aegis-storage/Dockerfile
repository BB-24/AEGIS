FROM golang:1.23-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/aegis-storage ./cmd/aegis-storage \
    && mkdir -p /out/storage

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/aegis-storage /aegis-storage
COPY --from=build --chown=nonroot:nonroot /out/storage /var/lib/aegis/storage
EXPOSE 9001 9102
USER nonroot:nonroot
ENTRYPOINT ["/aegis-storage"]

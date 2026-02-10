# Build
FROM golang:1.22 AS build
WORKDIR /src
COPY go.mod ./
COPY main.go ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/capport-shim

# Run
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/capport-shim /capport-shim
ENV PORT=8080
EXPOSE 8080
ENTRYPOINT ["/capport-shim"]

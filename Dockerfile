FROM golang:1.26-alpine AS build
WORKDIR /src
COPY . .
# docker build --build-arg VERSION=1.2.3 . ; empty: the version in main.go
ARG VERSION=""
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w ${VERSION:+-X main.version=$VERSION}" -o /out/gowitness-redamon .

# no shell, no package manager, a non-root user
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/gowitness-redamon /usr/local/bin/gowitness-redamon
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/gowitness-redamon"]

FROM --platform=$BUILDPLATFORM golang:1.27 AS build

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /src
COPY src/go.mod src/go.sum ./
RUN go mod download
COPY src/cmd ./cmd
COPY src/internal ./internal

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/wf-proxy ./cmd/wf-proxy

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/wf-proxy /wf-proxy
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/wf-proxy"]

FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /oci-hunter .

FROM gcr.io/distroless/static:nonroot
COPY --from=build /oci-hunter /oci-hunter
WORKDIR /data
# 挂载：-v ~/.oci:/home/nonroot/.oci:ro -v ~/.ssh/id_ed25519.pub:/home/nonroot/.ssh/id_ed25519.pub:ro -v $PWD:/data
ENV HOME=/home/nonroot
ENTRYPOINT ["/oci-hunter"]
CMD ["-c", "/data/config.env"]

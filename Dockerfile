# SPDX-License-Identifier: Apache-2.0
FROM golang:1.26.11-alpine AS build

WORKDIR /src

COPY go.mod go.sum* ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown

RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
    -o /out/voicy ./cmd/voicy

FROM alpine:3.24

# ffmpeg extracts the audio track from video and from oversized recordings
# before they reach Deepgram, which is what Deepgram recommends for large video
# and what keeps a hundred-megabyte upload from crossing the network twice.
RUN apk add --no-cache ca-certificates ffmpeg \
    && adduser -D -H -u 10001 voicy

WORKDIR /app

COPY --from=build /out/voicy /app/voicy
COPY migrations /app/migrations

# DPDFNet (Ceva, Apache-2.0) for DENOISE_FILTER=dpdfnet, pinned to one
# Hugging Face revision and checked by digest, so a rebuild cannot pick up
# different weights. The Go service runs it itself; this is only data.
ADD --checksum=sha256:371d26182aff0e1e0d31354e24c81f79cd57458f5a7dd003fc10a7ebf64255e0 \
    --chmod=0644 \
    https://huggingface.co/Ceva-IP/DPDFNet/resolve/dd6818d00f50c836fed43a6243ebe49116de5964/onnx/baseline.onnx \
    /app/models/dpdfnet-baseline.onnx

# docker inspect answers which build is running without starting it.
ARG VERSION=dev
ARG COMMIT=none
LABEL org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.source="https://github.com/asterfield-dev/voicy"
USER voicy

EXPOSE 8080

ENTRYPOINT ["/app/voicy"]

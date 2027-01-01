# Application image for account-pool-balancer.
# Uses the prebuilt runtime base image (Dockerfile.base) so regular releases
# only compile the Go binary and copy lightweight Python worker scripts.
ARG BASE_IMAGE=ghcr.io/yeschoy/account-pool-balancer-base:latest

FROM golang:1.26-bookworm AS build
ARG GIT_REVISION=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.buildRevision=${GIT_REVISION}" -o /odb ./cmd/odb

FROM ${BASE_IMAGE}

ARG GIT_REVISION=unknown
ARG BUILD_DATE=unknown

# ---- Deploy registrar scripts ----
COPY tools/deploy_registrar.py tools/deploy_payment.py tools/fp_layer.py \
     tools/proxy_bridge.py tools/gen_ua_pool.py \
     tools/deploy_quota.py tools/ads_transport.py tools/ads_remote.py \
     tools/ads_provision.py tools/ads_tunnel_daemon.py \
     /usr/local/share/deploy-signup/
COPY tools/data/ua_pool.json /usr/local/share/deploy-signup/data/ua_pool.json

# ---- Mistral registrar scripts ----
COPY tools/mistral/ /usr/local/share/mistral-signup/

RUN chmod -R a+rX /usr/local/share/deploy-signup /usr/local/share/mistral-signup

COPY --from=build /odb /usr/local/bin/odb

LABEL org.opencontainers.image.source="https://github.com/yeschoy/account-pool-balancer" \
      org.opencontainers.image.revision="${GIT_REVISION}" \
      org.opencontainers.image.created="${BUILD_DATE}"

USER 1000:1000
ENV HOME=/home/odb \
    MISTRAL_BROWSER_CHANNEL=chrome \
    DEPLOY_REGISTRAR=/usr/local/share/deploy-signup/deploy_registrar.py \
    DEPLOY_PYTHON=/opt/deploy-signup/bin/python \
    MISTRAL_WORKER=/usr/local/share/mistral-signup/worker.py \
    MISTRAL_WORKER_PYTHON=/opt/mistral-signup/bin/python \
    MISTRAL_WORKER_ROOT=/usr/local/share/mistral-signup/signup \
    ODB_ADDR=:8790 \
    ODB_DATA_DIR=/data
EXPOSE 8790
VOLUME ["/data"]
ENTRYPOINT ["odb"]

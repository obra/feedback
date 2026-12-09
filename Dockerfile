# syntax=docker/dockerfile:1

FROM golang:1.26-bookworm AS build
ARG FEEDBACK_COMMIT=""
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/obra/feedback/internal/version.Commit=${FEEDBACK_COMMIT}" \
    -o /out/feedback ./cmd/feedback

FROM debian:bookworm-slim
ARG TARGETARCH
ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      dbus-x11 \
      fluxbox \
      fonts-liberation \
      fonts-noto-color-emoji \
      gnupg \
      novnc \
      tini \
      websockify \
      x11vnc \
      xvfb \
    && if [ "${TARGETARCH}" = "amd64" ] || [ "$(dpkg --print-architecture)" = "amd64" ]; then \
         install -d -m 0755 /etc/apt/keyrings \
         && curl -fsSL https://dl.google.com/linux/linux_signing_key.pub | gpg --dearmor -o /etc/apt/keyrings/google-chrome.gpg \
         && echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/google-chrome.gpg] http://dl.google.com/linux/chrome/deb/ stable main" > /etc/apt/sources.list.d/google-chrome.list \
         && apt-get update \
         && apt-get install -y --no-install-recommends google-chrome-stable; \
       else \
         apt-get install -y --no-install-recommends chromium; \
       fi \
    && rm -rf /var/lib/apt/lists/*

RUN groupadd -g 1000 feedback \
    && useradd -u 1000 -g feedback -m -d /home/feedback -s /bin/sh feedback \
    && mkdir -p /data/chrome-profile /data/media /tmp/.X11-unix \
    && chmod 1777 /tmp/.X11-unix \
    && chown -R feedback:feedback /data /home/feedback

COPY --from=build /out/feedback /usr/local/bin/feedback

ENV FEEDBACK_ADDR=:8090 \
    FEEDBACK_DB_PATH=/data/feedback.db \
    FEEDBACK_MEDIA_DIR=/data/media \
    FEEDBACK_CHROME_PROFILE_DIR=/data/chrome-profile \
    HOME=/home/feedback

VOLUME ["/data"]
USER feedback
EXPOSE 8090

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/feedback"]
CMD ["serve"]

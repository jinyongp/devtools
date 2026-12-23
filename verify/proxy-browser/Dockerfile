FROM mcr.microsoft.com/playwright:v1.66.1-noble@sha256:6e51ecafc37cbc4a35e851b5610767561f89e7f0de7d2e91032b74a24f854199

# Import test roots only inside this disposable browser image/container.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates libnss3-tools \
    && rm -rf /var/lib/apt/lists/*

COPY entrypoint.sh /proxy-browser-entrypoint.sh
ENTRYPOINT ["sh", "/proxy-browser-entrypoint.sh"]

FROM mcr.microsoft.com/playwright:v1.65.2-noble@sha256:d25b33f3d4d72b7cdc149823ebe8ced8df5d9cd2ceb543cfc92e1bfac071d2e5

# Import test roots only inside this disposable browser image/container.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates libnss3-tools \
    && rm -rf /var/lib/apt/lists/*

COPY entrypoint.sh /proxy-browser-entrypoint.sh
ENTRYPOINT ["sh", "/proxy-browser-entrypoint.sh"]

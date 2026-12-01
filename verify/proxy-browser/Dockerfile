FROM mcr.microsoft.com/playwright:v1.65.1-noble@sha256:1507cbfc550a63a6b7396791ca4f00df17beb56342d2447b3f106c306f525579

# Import test roots only inside this disposable browser image/container.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates libnss3-tools \
    && rm -rf /var/lib/apt/lists/*

COPY entrypoint.sh /proxy-browser-entrypoint.sh
ENTRYPOINT ["sh", "/proxy-browser-entrypoint.sh"]

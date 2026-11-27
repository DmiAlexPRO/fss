FROM node:22.23.4-bookworm-slim@sha256:5ec23b7c622b00547753bc6ffd78085dd868a68aeb41c8e0a1418f033e13d96d AS dependencies
WORKDIR /src
COPY package.json package-lock.json ./
RUN npm ci

FROM dependencies AS browser-integration
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/browsers
RUN npx playwright install --with-deps chromium
COPY playwright.config.ts ./
COPY test/local.integration.spec.ts test/browser-fixture.ts ./test/

FROM dependencies AS build
COPY . .
RUN npm run build

FROM alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk add --no-cache nginx=1.30.8-r0 \
    && printf 'include /tmp/fss-nginx.conf;\n' > /etc/nginx/nginx.conf
COPY nginx.conf /etc/nginx/fss-nginx.template
COPY nginx-proxy.conf /etc/nginx/fss-proxy.conf
COPY nginx-entrypoint.sh /usr/local/bin/fss-nginx
COPY --from=build /src/dist/ /usr/share/nginx/html/
USER 101:101
STOPSIGNAL SIGQUIT
ENTRYPOINT ["/bin/sh", "/usr/local/bin/fss-nginx"]
CMD ["-g", "daemon off;"]

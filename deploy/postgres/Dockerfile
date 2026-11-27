FROM postgres:16.16-alpine3.24@sha256:f2f98726820d0342055351c6e9d36e705f5bfffb3dd53ff556325114b08afb6d

RUN apk add --no-cache libxml2=2.13.9-r5 \
    && rm /usr/local/bin/gosu \
    && sed -i 's/^\(postgres:[^:]*:\)70:70:/\1999:999:/' /etc/passwd \
    && sed -i '/^ping:[^:]*:999:/d; s/^\(postgres:[^:]*:\)70:/\1999:/' /etc/group \
    && test "$(id -u postgres)" = 999 \
    && test "$(id -g postgres)" = 999 \
    && test "$(id -gn postgres)" = postgres \
    && chown 999:999 /var/lib/postgresql /var/lib/postgresql/data /var/run/postgresql
USER 999:999

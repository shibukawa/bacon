# syntax=docker/dockerfile:1

# Made by {{.Prog}} init. The comments tell what each step does; the
# Dockerfile reference is at https://docs.docker.com/reference/dockerfile/
{{if .composer}}
# The packages of Composer, without those of development.
FROM composer:lts AS deps
WORKDIR /app
COPY composer.json composer.lock* ./
RUN --mount=type=cache,target=/tmp/cache \
    composer install --no-dev --no-interaction --no-scripts --no-autoloader && \
    composer dump-autoload --no-dev --optimize
{{end}}
# PHP with Apache, which serves /var/www/html on port 80. Apache starts as
# root to take the port and runs the requests as www-data.
FROM php:{{.version}}-apache AS final

# The settings of PHP for production.
RUN mv "$PHP_INI_DIR/php.ini-production" "$PHP_INI_DIR/php.ini"

COPY . /var/www/html
{{if .composer}}COPY --from=deps /app/vendor/ /var/www/html/vendor
{{end}}
EXPOSE 80

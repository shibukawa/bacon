# syntax=docker/dockerfile:1

# Made by {{.Prog}} init. The comments tell what each step does; the
# Dockerfile reference is at https://docs.docker.com/reference/dockerfile/

ARG JAVA_VERSION={{.version}}

# The build stage has Maven and the JDK; only the jar goes on.
FROM maven:3-eclipse-temurin-${JAVA_VERSION} AS build
WORKDIR /build
COPY . .

# Package the application without its tests, and copy out the jar (not the one
# of the sources or the plain one of Spring Boot).
RUN --mount=type=cache,target=/root/.m2 \
    mvn --batch-mode -DskipTests package && \
    cp "$(ls target/*.jar | grep -v -e '-sources\.jar$' -e '-javadoc\.jar$' -e '-plain\.jar$' | head -n 1)" /app.jar

# The final stage has only the JRE.
FROM eclipse-temurin:${JAVA_VERSION}-jre AS final

# Run as a user without privileges.
ARG UID=10001
RUN useradd --system --uid "${UID}" --no-create-home --shell /usr/sbin/nologin appuser
USER appuser

COPY --from=build /app.jar /app.jar
{{if .port}}
EXPOSE {{.containerPort}}
{{end}}
ENTRYPOINT ["java", "-jar", "/app.jar"]

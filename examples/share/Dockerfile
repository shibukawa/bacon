FROM python:3.13-slim
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY inspector.proto .
RUN python -m grpc_tools.protoc -I. --python_out=. --grpc_python_out=. inspector.proto
COPY . .
# This adds spans for Flask, requests, gRPC and Redis without a change of the
# programs.
ENV OTEL_PYTHON_FLASK_EXCLUDED_URLS=health
ENTRYPOINT ["opentelemetry-instrument", "python", "-u"]

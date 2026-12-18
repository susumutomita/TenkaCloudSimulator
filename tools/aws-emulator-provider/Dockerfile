# Build the provider separately on a matching OS and architecture.
# Use an existing local base with glibc and the required shared libraries.
ARG BASE=local-provider-base:latest
FROM ${BASE}
COPY --chmod=0755 aws-emulator /usr/local/bin/aws-emulator
ENV MALLOC_ARENA_MAX=2 MALLOC_TRIM_THRESHOLD_=262144
ENV AWS_EMULATOR_LAMBDA_MAX_ASYNC_WORKERS=1 AWS_EMULATOR_LAMBDA_MAX_IDLE_ENVIRONMENTS=1
USER 1000
ENTRYPOINT ["/usr/local/bin/aws-emulator", "-b", "0.0.0.0", "--telemetry", "off"]

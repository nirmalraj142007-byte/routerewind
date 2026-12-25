# The image of the Cloud Run job k6-load: the pinned k6 (docs/VERSIONS.md) and
# the scripts. The job runs `k6 run /scripts/<name>.js`.
FROM grafana/k6:2.4.0
COPY *.js /scripts/

# A small application for the resilience rig: it writes its environment and
# its version where the rig can read them, then serves them over HTTP. It
# leaves one helper process (sleep) beside the server, and exits a second
# after its start while the variable CRASH is set.
#   docker build --build-arg VERSION=2 .
#   docker build --build-arg VERSION=3 --build-arg EXIT_AFTER=2 .   # exits two seconds after it starts
#   docker build --build-arg VERSION=4 --build-arg PAD_MB=300 .     # a 300 MB layer, for a pull that takes a while
FROM public.ecr.aws/docker/library/busybox:1.36
ARG VERSION=1
ARG EXIT_AFTER=
ARG PAD_MB=0
ENV IMAGE_VAR=from-image-${VERSION}
RUN mkdir -p /www /fleetwide && echo "env-app v${VERSION}" > /www/version.txt \
 && if [ "${PAD_MB}" != 0 ]; then dd if=/dev/urandom of=/pad.bin bs=1M count=${PAD_MB} 2>/dev/null; fi \
 && printf 'name: env-app\nversion: "%s"\nhealth:\n  http: http://127.0.0.1:8080/version.txt\n  interval: 2s\n  timeout: 1s\n  grace: 3s\n  failure_threshold: 2\n  restart_backoff: 1s\nrollback:\n  on_unhealthy_for: 6s\n' "${VERSION}" > /fleetwide/fleetwide.yaml \
 && printf '#!/bin/sh\nenv | sort > /www/env.txt\nif [ -n "%s" ]; then sleep %s; exit 3; fi\nif [ -n "$CRASH" ]; then sleep 1; exit 3; fi\nsleep 86400 &\nexec httpd -f -p 8080 -h /www\n' "${EXIT_AFTER}" "${EXIT_AFTER:-0}" > /start.sh && chmod +x /start.sh
CMD ["/start.sh"]

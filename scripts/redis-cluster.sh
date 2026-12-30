#!/bin/sh
# Three-master Redis Cluster in one container, for the memory-store cluster test:
#
#   docker run -d --name authorizer_redis_cluster -p 127.0.0.1:7101-7103:7101-7103 \
#     -v "$PWD/scripts/redis-cluster.sh:/redis-cluster.sh:ro" redis:7.4-alpine sh /redis-cluster.sh
#   TEST_ENABLE_REDIS_CLUSTER=1 go test -run Cluster ./internal/memory_store/
#
# It is up once /tmp/ready exists. Nodes announce 127.0.0.1 so a client on the
# host can follow redirects.
set -e
for port in 7101 7102 7103; do
	redis-server --port "$port" --cluster-enabled yes --cluster-config-file "nodes-$port.conf" \
		--cluster-announce-ip 127.0.0.1 --protected-mode no --save '' --daemonize yes
done
for port in 7101 7102 7103; do
	until redis-cli -p "$port" ping >/dev/null 2>&1; do sleep 0.2; done
done
redis-cli --cluster create 127.0.0.1:7101 127.0.0.1:7102 127.0.0.1:7103 --cluster-yes
for port in 7101 7102 7103; do
	until redis-cli -p "$port" cluster info | grep -q cluster_state:ok; do sleep 0.2; done
done
touch /tmp/ready
exec sleep infinity

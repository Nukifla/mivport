FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends osm2pgsql osmium-tool postgresql-client gdal-bin tippecanoe curl ca-certificates \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /importer
COPY mivport.lua filters.txt postprocess.sql import.sh export.sh regions.txt ./
ENTRYPOINT ["/importer/import.sh"]

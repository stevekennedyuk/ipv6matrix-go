CREATE TEMP VIEW IF NOT EXISTS go_joined AS
SELECT j.type,j.domain,j.host,j.priority,j.tld,i4.ip AS ip4,i6.ip AS ip6,
 i4.asn,i4.city,i4.region_name,i4.country_code,i4.longitude,i4.latitude,
 i6.valid,i6.id,i6.type AS ip6_type,
 p4.count AS ping_count,p4.min AS min4,p4.avg AS avg4,p4.max AS max4,p4.mdev AS mdev4,
 p6.min AS min6,p6.avg AS avg6,p6.max AS max6,p6.mdev AS mdev6,
 t4.port25 AS smtp4,t4.port80 AS http4,t4.port443 AS https4,t4.starttls AS tls4,
 t6.port25 AS smtp6,t6.port80 AS http6,t6.port443 AS https6,t6.starttls AS tls6,
 r4.reverse AS reverse4,r6.reverse AS reverse6,
 tr4.mtu AS mtu4,tr4.hops AS hops4,tr4.path AS path4,
 tr6.mtu AS mtu6,tr6.hops AS hops6,tr6.path AS path6
FROM job j JOIN ip4 i4 ON j.host=i4.host JOIN ip6 i6 ON j.host=i6.host
JOIN ping p4 ON i4.ip=p4.ip JOIN ping p6 ON i6.ip=p6.ip
JOIN tcp t4 ON i4.ip=t4.ip JOIN tcp t6 ON i6.ip=t6.ip
JOIN rdns r4 ON i4.ip=r4.ip JOIN rdns r6 ON i6.ip=r6.ip
JOIN tracert tr4 ON i4.ip=tr4.ip JOIN tracert tr6 ON i6.ip=tr6.ip;

CREATE TEMP VIEW IF NOT EXISTS go_host_metrics AS
SELECT DISTINCT host,type,tld,ip4,ip6,country_code,avg4,avg6,hops4,hops6 FROM go_joined;

CREATE TEMP VIEW IF NOT EXISTS go_domain_summary AS
SELECT d.domain,d.tld,
 COALESCE((SELECT NULLIF(country_code,'n/a') FROM go_joined x WHERE x.domain=d.domain AND country_code!='n/a' ORDER BY CASE type WHEN 'WWW' THEN 0 WHEN 'NS' THEN 1 WHEN 'MX' THEN 2 ELSE 3 END,host LIMIT 1),'ZZ') AS country,
 SUM(type='WWW' AND (ip4!='n/a' OR ip6!='n/a')) AS www_hosts,
 SUM(type='WWW' AND ip6!='n/a') AS www_hosts6,
 SUM(type='NS' AND host!='n/a') AS ns_hosts,
 SUM(type='NS' AND ip6!='n/a') AS ns_hosts6,
 SUM(type='MX' AND host!='n/a') AS mx_hosts,
 SUM(type='MX' AND ip6!='n/a') AS mx_hosts6,
 SUM(type='NTP' AND (ip4!='n/a' OR ip6!='n/a')) AS ntp_hosts,
 SUM(type='NTP' AND ip6!='n/a') AS ntp_hosts6,
 SUM(type='WWW' AND http4='True') AS http4,SUM(type='WWW' AND http6='True') AS http6,
 SUM(type='WWW' AND https4='True') AS https4,SUM(type='WWW' AND https6='True') AS https6,
 SUM(type='MX' AND smtp4='True') AS smtp4,SUM(type='MX' AND smtp6='True') AS smtp6,
 SUM(CASE WHEN avg4 IS NOT NULL AND avg6 IS NOT NULL THEN avg4>avg6 ELSE 0 END) AS faster,
 COALESCE(SUM(CASE WHEN avg4 IS NOT NULL AND avg6 IS NOT NULL THEN avg6 END)/NULLIF(SUM(CASE WHEN avg4 IS NOT NULL AND avg6 IS NOT NULL THEN avg4 END),0),0) AS pingratio,
 SUM(CASE WHEN hops4 IS NOT NULL AND hops6 IS NOT NULL THEN hops4>hops6 ELSE 0 END) AS fewer,
 COALESCE(1.0*SUM(CASE WHEN hops4 IS NOT NULL AND hops6 IS NOT NULL THEN hops6 END)/NULLIF(SUM(CASE WHEN hops4 IS NOT NULL AND hops6 IS NOT NULL THEN hops4 END),0),0) AS hopratio
FROM go_domains d JOIN go_joined j ON d.domain=j.domain GROUP BY d.domain,d.tld;

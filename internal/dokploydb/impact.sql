WITH resources(kind,id,name,app,dbname,env) AS (
  SELECT 'application', "applicationId", name, "appName", '', "environmentId" FROM public."application" WHERE "serverId" IS NOT DISTINCT FROM $1::text
  UNION ALL
  SELECT 'compose', "composeId", name, "appName", '', "environmentId" FROM public."compose" WHERE "serverId" IS NOT DISTINCT FROM $1::text
  UNION ALL
  SELECT 'postgres', "postgresId", name, "appName", "databaseName", "environmentId" FROM public."postgres" WHERE "serverId" IS NOT DISTINCT FROM $1::text
  UNION ALL
  SELECT 'mysql', "mysqlId", name, "appName", '', "environmentId" FROM public."mysql" WHERE "serverId" IS NOT DISTINCT FROM $1::text
  UNION ALL
  SELECT 'mariadb', "mariadbId", name, "appName", '', "environmentId" FROM public."mariadb" WHERE "serverId" IS NOT DISTINCT FROM $1::text
  UNION ALL
  SELECT 'mongo', "mongoId", name, "appName", '', "environmentId" FROM public."mongo" WHERE "serverId" IS NOT DISTINCT FROM $1::text
  UNION ALL
  SELECT 'redis', "redisId", name, "appName", '', "environmentId" FROM public."redis" WHERE "serverId" IS NOT DISTINCT FROM $1::text
  UNION ALL
  SELECT 'libsql', "libsqlId", name, "appName", '', "environmentId" FROM public."libsql" WHERE "serverId" IS NOT DISTINCT FROM $1::text
  UNION ALL
  SELECT 'web-server', 'panel', 'Dokploy', '', '', NULL WHERE $1::text IS NULL
), schedules AS (
  SELECT 'volume' AS category, "volumeBackupId" AS id, "destinationId" AS dest, enabled, prefix,
    "volumeName" AS volume, '' AS dbname, "serviceName" AS service, "appName" AS backup_name, '' AS custom,
    "serviceType"::text AS kind, coalesce("applicationId","composeId","postgresId","mysqlId","mariadbId","redisId","mongoId","libsqlId") AS owner
  FROM public.volume_backup
  UNION ALL
  SELECT "databaseType"::text, "backupId", "destinationId", enabled, prefix, '', database, "serviceName", "appName", "customName",
    CASE WHEN "composeId" IS NOT NULL THEN 'compose' ELSE "databaseType"::text END,
    CASE WHEN "databaseType"='web-server' THEN 'panel' ELSE coalesce("composeId","postgresId","mysqlId","mariadbId","mongoId","libsqlId") END
  FROM public.backup
), history AS (
  SELECT "volumeBackupId" IS NOT NULL AS volume, coalesce("volumeBackupId","backupId") AS id,
    (array_agg(status::text ORDER BY "createdAt" DESC,"deploymentId" DESC))[1] AS latest,
    (array_agg("createdAt" ORDER BY "finishedAt" DESC NULLS LAST) FILTER (WHERE status='done'))[1] AS started,
    max("finishedAt") FILTER (WHERE status='done') AS success,
    max("createdAt") FILTER (WHERE status IN ('error','cancelled')) AS failure
  FROM public.deployment WHERE "volumeBackupId" IS NOT NULL OR "backupId" IS NOT NULL GROUP BY 1,2
)
SELECT r.kind, r.id, r.name, r.app, r.dbname, CASE WHEN r.kind='web-server' THEN '' ELSE p.name END, CASE WHEN r.kind='web-server' THEN '' ELSE e.name END,
  coalesce((SELECT jsonb_agg(
    CASE WHEN d.host LIKE '%/%' THEN ''
         WHEN d.path = '/' THEN d.host
         WHEN d.path LIKE '/%' THEN d.host || d.path
         ELSE '' END ORDER BY d.host, d.path)
    FROM public.domain d WHERE d.enabled AND
     ((r.kind='application' AND d."applicationId"=r.id) OR (r.kind='compose' AND d."composeId"=r.id))), '[]'),
  coalesce((SELECT jsonb_agg(jsonb_build_object('type',m.type,'name',coalesce(m."volumeName",m."hostPath",m."filePath"),'path',m."mountPath") ORDER BY m."mountId")
    FROM public.mount m WHERE m."serviceType"::text=r.kind AND to_jsonb(m)->>(r.kind||'Id')=r.id), '[]'),
  coalesce((SELECT jsonb_agg(jsonb_build_object(
    'kind',b.category,'id',b.id,'destination',b.dest,'enabled',b.enabled,'encrypted',d."encryptionEnabled",
    'volume',b.volume,'database',b.dbname,'serviceName',b.service,'prefix',b.prefix,
    'backupName',b.backup_name,'customName',b.custom,'latest',h.latest,'started',h.started,'lastSuccess',h.success,'lastFailure',h.failure)
    ORDER BY b.category,b.id)
    FROM schedules b LEFT JOIN history h ON h.volume=(b.category='volume') AND h.id=b.id
    LEFT JOIN public.destination d ON d."destinationId"=b.dest
    WHERE b.kind=r.kind AND b.owner=r.id), '[]')
FROM resources r LEFT JOIN public.environment e ON e."environmentId"=r.env
LEFT JOIN public.project p ON p."projectId"=e."projectId"
ORDER BY p.name,e.name,r.kind,r.id

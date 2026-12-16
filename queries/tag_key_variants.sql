-- Tag keys spelled more than one way, such as Env, env and ENV, with where each spelling
-- is set. Azure treats them as one tag; JSON lookups such as tags ->> '$.env' do not, so
-- these are worth standardizing.
SELECT tag_key, tag_key_as_set, scope, count(*) AS places
FROM tags_by_scope
WHERE tag_key IN (
    SELECT tag_key FROM tags_by_scope GROUP BY tag_key HAVING count(DISTINCT tag_key_as_set) > 1
)
GROUP BY ALL
ORDER BY tag_key, places DESC;

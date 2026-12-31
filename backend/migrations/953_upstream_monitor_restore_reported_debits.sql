-- Recover amounts when the daily row retains the original upstream debit.
-- Sub2API returns the payable amount directly. NewAPI reports quota units.
WITH receipts AS (
    SELECT d.id, (d.debit_basis->>'raw')::numeric AS raw,
           (d.debit_basis #>> '{conversion,quota_per_unit}')::numeric AS quota_per_unit,
           c.type
    FROM upmon_daily d JOIN upmon_channels c ON c.id = d.channel_id
    WHERE d.currency = 'USD'
      AND d.debit_basis->>'raw' IS NOT NULL
      AND (d.debit_basis #>> '{conversion,multiplier}')::numeric <> 1
      AND ((c.type = 'sub2api' AND d.source = 'upstream_refresh_normalized') OR
           (c.type = 'newapi' AND d.source = 'upstream_refresh'
            AND (d.debit_basis #>> '{conversion,quota_per_unit}')::numeric > 0))
), restored AS (
    SELECT id, CASE WHEN type = 'sub2api' THEN raw
                    ELSE round(raw::numeric(1000, 350) / quota_per_unit, 16) END AS amount
    FROM receipts
)
UPDATE upmon_daily d SET
    latest_value = CASE WHEN d.latest_value IS NOT NULL THEN r.amount END,
    final_value = CASE WHEN d.final_value IS NOT NULL THEN r.amount END,
    debit_basis = d.debit_basis || jsonb_build_object('conversion',
        (d.debit_basis->'conversion') || '{"multiplier":"1","mode":"divide"}'::jsonb),
    revision = d.revision + 1,
    updated_at = NOW()
FROM restored r WHERE r.id = d.id;

-- Preserve older values as estimates where the original upstream amount was
-- omitted. A zero debit is independent of the recharge factor.
UPDATE upmon_daily d SET
    source = CASE WHEN d.source = 'billing_probe' THEN 'billing_probe_historical_rate'
                  ELSE c.type || '_closed_day_estimate' END,
    revision = d.revision + 1,
    updated_at = NOW()
FROM upmon_channels c
WHERE c.id = d.channel_id AND d.currency = 'USD'
  AND COALESCE(d.final_value, d.latest_value) <> 0
  AND d.debit_basis->>'raw' IS NULL
  AND ((c.type = 'sub2api' AND d.source = 'upstream_refresh_normalized') OR
       (c.type = 'newapi' AND d.source = 'upstream_refresh') OR
       (c.type = 'sub2api' AND d.source = 'billing_probe'
        AND c.recharge_multiplier > 0 AND c.recharge_multiplier <> 1));

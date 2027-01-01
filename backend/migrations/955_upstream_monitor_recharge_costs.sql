-- Rebuild affected daily costs from the original upstream amount. Only use
-- the channel rate when the receipt was observed under the same configuration.
WITH receipts AS (
    SELECT d.id, (d.debit_basis->>'raw')::numeric AS raw,
           (d.debit_basis #>> '{conversion,quota_per_unit}')::numeric AS quota_per_unit,
           c.recharge_multiplier AS factor, c.recharge_multiplier_mode AS mode
    FROM upmon_daily d JOIN upmon_channels c ON c.id = d.channel_id
    WHERE c.recharge_multiplier > 0 AND c.recharge_multiplier < 'Infinity'::numeric
      AND c.recharge_multiplier <> 1
      AND d.currency = 'USD'
      AND d.debit_basis->>'raw' IS NOT NULL
      AND d.debit_basis->>'channel_revision' = c.revision::text
      AND d.debit_basis #>> '{conversion,multiplier}' = '1'
      AND ((c.type = 'sub2api' AND d.source = 'upstream_refresh_normalized') OR
           (c.type = 'newapi' AND d.source = 'upstream_refresh'
            AND (d.debit_basis #>> '{conversion,quota_per_unit}')::numeric > 0))
), numerators AS (
    SELECT id, factor, mode, CASE WHEN mode = 'multiply' THEN raw * factor ELSE raw END AS numerator,
           COALESCE(quota_per_unit, 1) * CASE WHEN mode = 'divide' THEN factor ELSE 1 END AS denominator
    FROM receipts
), converted AS (
    SELECT id, factor, mode, CASE WHEN denominator = 1 THEN numerator
                ELSE round(numerator::numeric(1000, 350) / denominator, 16) END AS amount
    FROM numerators
)
UPDATE upmon_daily d SET
    latest_value = CASE WHEN d.latest_value IS NOT NULL THEN n.amount END,
    final_value = CASE WHEN d.final_value IS NOT NULL THEN n.amount END,
    debit_basis = jsonb_set(d.debit_basis, '{conversion}', (d.debit_basis->'conversion') ||
                  jsonb_build_object('multiplier', n.factor::text, 'mode', n.mode)),
    revision = d.revision + 1, updated_at = NOW()
FROM converted n WHERE n.id = d.id;

-- A later channel revision or a missing receipt cannot prove the original rate.
-- Keep these amounts available for reconciliation and flag them as estimates.
UPDATE upmon_daily d SET
    source = CASE WHEN d.source = 'billing_probe' THEN 'billing_probe_historical_rate'
                  ELSE c.type || '_closed_day_estimate' END,
    revision = d.revision + 1, updated_at = NOW()
FROM upmon_channels c
WHERE d.channel_id = c.id AND d.currency = 'USD'
  AND c.recharge_multiplier > 0 AND c.recharge_multiplier < 'Infinity'::numeric
  AND c.recharge_multiplier <> 1 AND COALESCE(d.final_value, d.latest_value) > 0
  AND COALESCE(d.debit_basis #>> '{conversion,multiplier}', '1') = '1'
  AND ((c.type = 'sub2api' AND d.source IN ('upstream_refresh_normalized', 'billing_probe')) OR
       (c.type = 'newapi' AND d.source = 'upstream_refresh'));

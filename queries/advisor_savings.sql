-- Advisor's cost recommendations, largest estimated annual saving first.
SELECT s.name AS subscription, a.impact, a.impacted_type, a.impacted_name, a.problem,
       round(a.annual_savings, 2) AS annual_savings, a.savings_currency
FROM advisor_cost a
LEFT JOIN subscriptions s USING (subscription_id)
ORDER BY a.annual_savings DESC NULLS LAST;

BEGIN;

ALTER TABLE payments
    DROP CONSTRAINT payments_payee_firm_id_fkey,
    DROP CONSTRAINT payments_payer_firm_id_fkey;

DROP INDEX firms_uuid_key;

ALTER TABLE firms DROP CONSTRAINT firms_pkey;

COMMIT;

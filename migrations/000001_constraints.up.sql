BEGIN;

ALTER TABLE firms ADD CONSTRAINT firms_pkey PRIMARY KEY (id);

CREATE UNIQUE INDEX firms_uuid_key ON firms (uuid);

ALTER TABLE payments
    ADD CONSTRAINT payments_payer_firm_id_fkey FOREIGN KEY (payer_firm_id) REFERENCES firms (id),
    ADD CONSTRAINT payments_payee_firm_id_fkey FOREIGN KEY (payee_firm_id) REFERENCES firms (id);

COMMIT;

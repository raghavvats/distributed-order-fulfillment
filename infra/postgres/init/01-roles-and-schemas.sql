-- One login role and one owned schema per service. Each role can only use
-- its own schema; cross-service data access must go through HTTP APIs.
-- Passwords are for local development only.

REVOKE CREATE ON SCHEMA public FROM PUBLIC;
REVOKE ALL ON DATABASE dof FROM PUBLIC;

CREATE ROLE orders_svc      LOGIN PASSWORD 'orders_pw';
CREATE ROLE inventory_svc   LOGIN PASSWORD 'inventory_pw';
CREATE ROLE payments_svc    LOGIN PASSWORD 'payments_pw';
CREATE ROLE fulfillment_svc LOGIN PASSWORD 'fulfillment_pw';

CREATE SCHEMA orders      AUTHORIZATION orders_svc;
CREATE SCHEMA inventory   AUTHORIZATION inventory_svc;
CREATE SCHEMA payments    AUTHORIZATION payments_svc;
CREATE SCHEMA fulfillment AUTHORIZATION fulfillment_svc;

REVOKE ALL ON SCHEMA orders, inventory, payments, fulfillment FROM PUBLIC;

ALTER ROLE orders_svc      SET search_path = orders;
ALTER ROLE inventory_svc   SET search_path = inventory;
ALTER ROLE payments_svc    SET search_path = payments;
ALTER ROLE fulfillment_svc SET search_path = fulfillment;

GRANT CONNECT ON DATABASE dof TO orders_svc, inventory_svc, payments_svc, fulfillment_svc;

-- Text printed on the packing slip that goes in the box.
ALTER TABLE shipments ADD COLUMN IF NOT EXISTS packing_slip TEXT;

-- 007_inventory_yaml.sql — Pending image pin by name for portable node
-- inventory YAML import (docs/PLANS/inventory-yaml.md Track 0).

ALTER TABLE nodes ADD COLUMN pending_pinned_image TEXT NOT NULL DEFAULT '';

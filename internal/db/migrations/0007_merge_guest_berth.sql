-- Guest berths are now marinas; the berth count stays in attrs.guest_berths.
-- Revisions and conflicts are rewritten too, so a revert or a resolved
-- conflict can never bring the old kind back.
UPDATE core.place SET kind = 'marina' WHERE kind = 'guest_berth';
UPDATE core.place_revision SET kind = 'marina' WHERE kind = 'guest_berth';
UPDATE core.edit_conflict SET incoming_value = '"marina"'
  WHERE field = 'kind' AND incoming_value = '"guest_berth"';
UPDATE core.edit_conflict SET current_value = '"marina"'
  WHERE field = 'kind' AND current_value = '"guest_berth"';
-- OSM visitor berths sit inside a marina or harbour that is already shown.
DELETE FROM osm.feature WHERE kind = 'guest_berth';
DELETE FROM core.kind WHERE name = 'guest_berth';

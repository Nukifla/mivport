-- osm2pgsql flex style: the sailing-relevant subset of OpenStreetMap.
--
-- Every kept object becomes one row in osm_import.feature with our `kind`
-- (see core.kind, migration 0001) and a `class`:
--   marine  always kept
--   shore   kept only near a marine "anchor" feature (see postprocess.sql)
--
-- The first matching rule wins, so more specific rules come first.

local SCHEMA = os.getenv('MIVPORT_IMPORT_SCHEMA') or 'osm_import'

local feature = osm2pgsql.define_table({
    name = 'feature',
    schema = SCHEMA,
    ids = { type = 'any', type_column = 'osm_type', id_column = 'osm_id' },
    columns = {
        { column = 'kind', type = 'text', not_null = true },
        { column = 'class', type = 'text', not_null = true },
        { column = 'name', type = 'text' },
        { column = 'tags', type = 'jsonb', not_null = true },
        { column = 'geom', type = 'geometry', projection = 4326, not_null = true },
        { column = 'point', type = 'point', projection = 4326, not_null = true },
    },
    indexes = {},  -- created in postprocess.sql after pruning
})

-- seamark:small_craft_facility:category value -> kind (OpenSeaMap)
local SCF = {
    ['fuel_station'] = 'fuel',
    ['slipway'] = 'slipway',
    ['boat_hoist'] = 'boat_hoist',
    ['boatyard'] = 'boatyard',
    ['chandler'] = 'chandlery',
    ['sailmaker'] = 'sailmaker',
    ['pump-out'] = 'pump_out',
    ['waste_disposal'] = 'waste_disposal',
    ['drinking_water'] = 'water',
    ['toilets'] = 'toilets',
    ['showers'] = 'showers',
    ['launderette'] = 'laundry',
    ['electricity'] = 'electricity',
    ['visitors_mooring'] = 'mooring',
    ['nautical_club'] = 'club',
}

-- seamark:harbour:category values that mean a leisure harbour
local MARINA_CATEGORIES = {
    ['marina'] = true,
    ['marina_no_facilities'] = true,
    ['yacht_harbour'] = true,
}

local MOORING_CATEGORIES = {
    ['buoy'] = true,
    ['bouy'] = true,  -- common misspelling in the data
    ['trot'] = true,
}

-- Plain shore tags -> kind. Kept only near a marine anchor, unless the
-- object also carries a marine hint (see has_marine_hint).
local SHORE = {
    amenity = {
        toilets = 'toilets',
        shower = 'showers',
        drinking_water = 'water',
        water_point = 'water',
        sanitary_dump_station = 'pump_out',
        waste_disposal = 'waste_disposal',
        pharmacy = 'pharmacy',
        hospital = 'hospital',
        clinic = 'hospital',
        post_office = 'post_office',
        bank = 'bank',
        atm = 'atm',
        restaurant = 'restaurant',
        cafe = 'cafe',
        pub = 'pub',
        bar = 'pub',
    },
    shop = {
        laundry = 'laundry',
        supermarket = 'supermarket',
        convenience = 'convenience',
        bakery = 'bakery',
        hardware = 'hardware',
        doityourself = 'hardware',
    },
    government = {
        customs = 'customs',
    },
}

local SHORE_KEYS = { 'amenity', 'shop', 'government' }

local function split_semicolon(value)
    local out = {}
    for part in string.gmatch(value, '[^;]+') do
        out[#out + 1] = part:match('^%s*(.-)%s*$')
    end
    return out
end

-- Tags that say "this is for boats" on an otherwise generic amenity.
local function has_marine_hint(tags)
    return tags.boat == 'yes' or tags.motorboat == 'yes'
        or tags['seamark:type'] ~= nil
end

-- Returns kind, class or nil.
local function classify(tags)
    local seamark = tags['seamark:type']

    -- Harbours and marinas
    if tags.leisure == 'marina' then return 'marina', 'marine' end
    if seamark == 'harbour' then
        local cat = tags['seamark:harbour:category']
        if cat then
            for _, c in ipairs(split_semicolon(cat)) do
                if MARINA_CATEGORIES[c] then return 'marina', 'marine' end
            end
        end
        return 'harbour', 'marine'
    end
    if tags.harbour == 'yes' then return 'harbour', 'marine' end

    -- Anchoring and mooring
    if seamark == 'anchorage' or seamark == 'anchor_berth' then
        return 'anchorage', 'marine'
    end
    if seamark == 'mooring' then
        -- Buoys and trots are places to moor; piles, dolphins, bollards,
        -- posts and walls are mooring hardware drawn on charts.
        local cat = tags['seamark:mooring:category']
        if cat == nil or MOORING_CATEGORIES[cat] then return 'mooring', 'marine' end
        return nil
    end

    -- Harbour office and clubs
    if tags.office == 'harbour_master' or tags.amenity == 'harbourmaster' then
        return 'harbour_office', 'marine'
    end
    if tags.club == 'sailing' or tags.leisure == 'sailing_club' then
        return 'club', 'marine'
    end

    -- OpenSeaMap small craft facilities (value may be a ; list)
    if seamark == 'small_craft_facility' then
        local cat = tags['seamark:small_craft_facility:category']
        if cat then
            for _, c in ipairs(split_semicolon(cat)) do
                if SCF[c] then return SCF[c], 'marine' end
            end
        end
    end
    if seamark == 'fuel_station' then return 'fuel', 'marine' end

    -- Explicitly nautical services
    if tags.waterway == 'fuel' then return 'fuel', 'marine' end
    if tags.amenity == 'fuel' and has_marine_hint(tags) then
        return 'fuel', 'marine'
    end
    if tags.waterway == 'sanitary_dump_station' then return 'pump_out', 'marine' end
    if tags.leisure == 'slipway' then return 'slipway', 'marine' end
    if tags.waterway == 'boatyard' or tags.craft == 'boatbuilder'
        or tags.shop == 'boat_repair' then
        return 'boatyard', 'marine'
    end
    if tags.craft == 'sailmaker' then return 'sailmaker', 'marine' end
    if tags.shop == 'ship_chandler' or tags.shop == 'chandlery' then
        return 'chandlery', 'marine'
    end
    if tags.shop == 'boat' then return 'boat_shop', 'marine' end

    -- Shore amenities
    for _, key in ipairs(SHORE_KEYS) do
        local map = SHORE[key]
        local v = tags[key]
        if v and map[v] then
            if has_marine_hint(tags) then return map[v], 'marine' end
            return map[v], 'shore'
        end
    end

    return nil
end

local function add(object, geom)
    if geom == nil or geom:is_null() then return end
    local kind, class = classify(object.tags)
    if kind == nil then return end

    local point
    local gtype = geom:geometry_type()
    if gtype == 'POINT' then
        point = geom
    elseif gtype == 'POLYGON' or gtype == 'MULTIPOLYGON' then
        point = geom:pole_of_inaccessibility()
    else
        point = geom:centroid()
    end
    if point == nil or point:is_null() then return end

    feature:insert({
        kind = kind,
        class = class,
        name = object.tags.name,
        tags = object.tags,
        geom = geom,
        point = point,
    })
end

function osm2pgsql.process_node(object)
    if next(object.tags) == nil then return end
    add(object, object:as_point())
end

function osm2pgsql.process_way(object)
    if next(object.tags) == nil then return end
    if object.is_closed and object.tags.area ~= 'no' then
        add(object, object:as_polygon())
    else
        add(object, object:as_linestring())
    end
end

function osm2pgsql.process_relation(object)
    local t = object.tags.type
    if t == 'multipolygon' or t == 'boundary' then
        add(object, object:as_multipolygon())
    end
end

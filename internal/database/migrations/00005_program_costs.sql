-- +goose Up
-- What a facility, or the whole state, pays for a program over a period
-- (EN-342). A statewide record has no facility_id. Money is in cents. The app
-- refuses a record whose dates overlap another live record for the same
-- program and facility, or any record of the program when either one is
-- statewide, and names the record in the way.
CREATE TABLE programs.program_costs (
    id SERIAL PRIMARY KEY,
    program_id INTEGER NOT NULL REFERENCES programs.programs(id) ON UPDATE CASCADE,
    facility_id INTEGER REFERENCES public.facilities(id) ON UPDATE CASCADE,
    pricing_method VARCHAR(16) NOT NULL,
    start_date DATE NOT NULL,
    end_date DATE NOT NULL,
    seats_purchased INTEGER,
    price_per_seat_cents BIGINT,
    total_amount_cents BIGINT,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
    updated_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
    deleted_at TIMESTAMP WITH TIME ZONE,
    create_user_id INTEGER REFERENCES public.users(id) ON DELETE SET NULL,
    update_user_id INTEGER REFERENCES public.users(id) ON DELETE SET NULL,
    CONSTRAINT program_costs_dates CHECK (end_date >= start_date),
    CONSTRAINT program_costs_pricing CHECK (
        (pricing_method = 'per_seat' AND seats_purchased > 0 AND price_per_seat_cents >= 0 AND total_amount_cents IS NULL)
        OR (pricing_method = 'bulk' AND total_amount_cents >= 0 AND seats_purchased IS NULL AND price_per_seat_cents IS NULL)
    )
);
CREATE INDEX idx_program_costs_program_dates ON programs.program_costs(program_id, start_date) WHERE deleted_at IS NULL;
CREATE INDEX idx_program_costs_facility_id ON programs.program_costs(facility_id);
CREATE INDEX idx_program_costs_deleted_at ON programs.program_costs(deleted_at);

-- +goose Down
DROP TABLE programs.program_costs;

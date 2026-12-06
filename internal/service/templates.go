package service

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
)

// A library of common household and vehicle maintenance, so a new household
// starts with something useful rather than an empty list.
//
// Data rather than code, and every field is editable after it is applied: the
// intervals below are sensible defaults, not advice. A manufacturer's schedule
// beats any of them, which is why each template says where it came from.

// Template is one suggested task.
type Template struct {
	Slug     string `json:"slug"`
	Title    string `json:"title"`
	Category string `json:"category"`
	// Why explains the interval, so somebody changing it knows what they are
	// trading away.
	Why string `json:"why"`

	Kind domain.ScheduleKind `json:"kind"`
	// IntervalDays applies to after_completion, which is the right shape for
	// most maintenance: doing it late should move everything after it.
	IntervalDays int    `json:"interval_days,omitempty"`
	RRule        string `json:"rrule,omitempty"`
	// MeterThreshold and MeterUnit describe a usage trigger, paired with
	// IntervalDays as "whichever comes first".
	MeterThreshold float64 `json:"meter_threshold,omitempty"`
	MeterUnit      string  `json:"meter_unit,omitempty"`
	// NeedsAsset marks a template that only makes sense attached to something:
	// a car, a boiler, a mower.
	NeedsAsset bool `json:"needs_asset,omitempty"`
	// Seasonal bounds the active part of the year.
	SeasonStart string `json:"season_start,omitempty"`
	SeasonEnd   string `json:"season_end,omitempty"`
	LocalTime   string `json:"local_time"`
}

// Templates is the seeded library.
var Templates = []Template{
	// Home
	{
		Slug: "smoke-alarm-test", Title: "Test the smoke alarms", Category: "home",
		Why:  "Monthly is the interval every fire service recommends, and it takes a minute.",
		Kind: domain.KindFixed, RRule: "FREQ=MONTHLY;BYMONTHDAY=1", LocalTime: "18:00",
	},
	{
		Slug: "smoke-alarm-battery", Title: "Replace the smoke alarm batteries", Category: "home",
		Why:  "Yearly, whether or not it has chirped. A chirp at 3am is not a good reminder.",
		Kind: domain.KindAfterCompletion, IntervalDays: 365, LocalTime: "10:00",
	},
	{
		Slug: "hvac-filter", Title: "Change the HVAC filter", Category: "home",
		Why:  "Every 90 days is typical. A dirty filter makes the system work harder and costs more to run.",
		Kind: domain.KindAfterCompletion, IntervalDays: 90, NeedsAsset: true, LocalTime: "10:00",
	},
	{
		Slug: "water-filter", Title: "Replace the water filter", Category: "home",
		Why:  "Every six months, or sooner if the flow drops.",
		Kind: domain.KindAfterCompletion, IntervalDays: 182, NeedsAsset: true, LocalTime: "10:00",
	},
	{
		Slug: "gutters", Title: "Clear the gutters", Category: "home",
		Why:  "Twice a year, after the leaves come down and before the wet season.",
		Kind: domain.KindAfterCompletion, IntervalDays: 182, LocalTime: "10:00",
		SeasonStart: "03-01", SeasonEnd: "11-30",
	},
	{
		Slug: "water-heater-flush", Title: "Flush the water heater", Category: "home",
		Why:  "Yearly. Sediment shortens the tank's life and reduces how much hot water it holds.",
		Kind: domain.KindAfterCompletion, IntervalDays: 365, NeedsAsset: true, LocalTime: "10:00",
	},
	{
		Slug: "dryer-vent", Title: "Clean the dryer vent", Category: "home",
		Why:  "Yearly, and it is a genuine fire risk rather than a tidiness matter.",
		Kind: domain.KindAfterCompletion, IntervalDays: 365, NeedsAsset: true, LocalTime: "10:00",
	},

	// Vehicles: meter-driven, because distance matters more than dates.
	{
		Slug: "oil-change", Title: "Change the oil", Category: "auto",
		Why: "Whichever comes first: distance or time. Check the manufacturer's " +
			"schedule, which for a modern engine is often longer than this.",
		Kind: domain.KindMeter, IntervalDays: 182, MeterThreshold: 8000, MeterUnit: "km",
		NeedsAsset: true, LocalTime: "09:00",
	},
	{
		Slug: "tire-rotation", Title: "Rotate the tyres", Category: "auto",
		Why:  "Every 10,000 km keeps the wear even and the set lasting longer.",
		Kind: domain.KindMeter, MeterThreshold: 10000, MeterUnit: "km",
		NeedsAsset: true, LocalTime: "09:00",
	},
	{
		Slug: "cabin-filter", Title: "Replace the cabin air filter", Category: "auto",
		Why:  "Yearly, or when the vents start to smell.",
		Kind: domain.KindAfterCompletion, IntervalDays: 365,
		NeedsAsset: true, LocalTime: "09:00",
	},
	{
		Slug: "tire-pressure", Title: "Check the tire pressures", Category: "auto",
		Why:  "Monthly. Pressure drops with the temperature, so this matters most in winter.",
		Kind: domain.KindFixed, RRule: "FREQ=MONTHLY;BYMONTHDAY=1",
		NeedsAsset: true, LocalTime: "09:00",
	},
	{
		Slug: "ev-tire-check", Title: "Inspect the tyres", Category: "auto",
		Why: "Electric cars are heavier and deliver torque instantly, so tyres " +
			"wear faster than on a comparable petrol car.",
		Kind: domain.KindMeter, MeterThreshold: 8000, MeterUnit: "km",
		NeedsAsset: true, LocalTime: "09:00",
	},
	{
		Slug: "motorcycle-chain", Title: "Clean and lubricate the chain", Category: "auto",
		Why:  "Every 800 km, and after any wet ride.",
		Kind: domain.KindMeter, MeterThreshold: 800, MeterUnit: "km",
		NeedsAsset: true, LocalTime: "09:00",
	},
	{
		Slug: "rv-seals", Title: "Inspect the roof seals", Category: "auto",
		Why:  "Every six months. Water getting in is the most expensive thing that happens to an RV.",
		Kind: domain.KindAfterCompletion, IntervalDays: 182,
		NeedsAsset: true, LocalTime: "10:00",
	},

	// Pets
	{
		Slug: "pet-flea-treatment", Title: "Flea and tick treatment", Category: "pets",
		Why:  "Monthly through the warm months, or year round depending on where you live.",
		Kind: domain.KindAfterCompletion, IntervalDays: 30,
		NeedsAsset: true, LocalTime: "09:00",
	},
	{
		Slug: "pet-vet-checkup", Title: "Annual vet check-up", Category: "pets",
		Why:  "Yearly for a healthy adult animal, more often for the very young or old.",
		Kind: domain.KindAfterCompletion, IntervalDays: 365,
		NeedsAsset: true, LocalTime: "09:00",
	},

	// Garden, seasonal by nature.
	{
		Slug: "mow-lawn", Title: "Mow the lawn", Category: "garden",
		Why:  "Weekly in the growing season, and not at all outside it.",
		Kind: domain.KindAfterCompletion, IntervalDays: 7, LocalTime: "10:00",
		SeasonStart: "04-01", SeasonEnd: "10-31",
	},
	{
		Slug: "mower-service", Title: "Service the mower", Category: "garden",
		Why:  "Before the season starts, so a failure happens in the shed rather than mid-lawn.",
		Kind: domain.KindFixed, RRule: "FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=15", NeedsAsset: true, LocalTime: "10:00",
	},

	// Appliances
	{
		Slug: "fridge-coils", Title: "Clean the fridge coils", Category: "appliances",
		Why:  "Every six months. Dusty coils make the compressor run longer for the same cooling.",
		Kind: domain.KindAfterCompletion, IntervalDays: 182, NeedsAsset: true, LocalTime: "10:00",
	},
	{
		Slug: "dishwasher-clean", Title: "Run a dishwasher cleaning cycle", Category: "appliances",
		Why:  "Monthly keeps the filter and spray arms clear.",
		Kind: domain.KindFixed, RRule: "FREQ=MONTHLY;BYMONTHDAY=1", NeedsAsset: true, LocalTime: "20:00",
	},
	{
		Slug: "washing-machine-clean", Title: "Clean the washing machine", Category: "appliances",
		Why:  "Monthly on a hot empty cycle, which is what stops the door seal smelling.",
		Kind: domain.KindFixed, RRule: "FREQ=MONTHLY;BYMONTHDAY=15", NeedsAsset: true, LocalTime: "20:00",
	},

	// Seasonal
	{
		Slug: "heating-service", Title: "Service the heating", Category: "seasonal",
		Why:  "Before the cold arrives, not during the first cold snap when every engineer is booked.",
		Kind: domain.KindFixed, RRule: "FREQ=YEARLY;BYMONTH=9;BYMONTHDAY=15", NeedsAsset: true, LocalTime: "10:00",
	},
	{
		Slug: "outdoor-taps", Title: "Shut off and drain the outdoor taps", Category: "seasonal",
		Why:  "Before the first hard frost. A burst pipe inside a wall is a very expensive lesson.",
		Kind: domain.KindFixed, RRule: "FREQ=YEARLY;BYMONTH=11;BYMONTHDAY=1", LocalTime: "10:00",
	},
	{
		Slug: "clock-change-checks", Title: "Daylight saving checks", Category: "seasonal",
		Why:  "A convenient peg for the twice-yearly jobs that have no natural reminder.",
		Kind: domain.KindFixed, RRule: "FREQ=YEARLY;BYMONTH=3,11;BYMONTHDAY=1", LocalTime: "10:00",
	},
}

// TemplatesFor returns the library, optionally narrowed to one category.
func TemplatesFor(category string) []Template {
	if category == "" {
		return Templates
	}
	var out []Template
	for _, t := range Templates {
		if t.Category == category {
			out = append(out, t)
		}
	}
	return out
}

// TemplateBySlug finds one template.
func TemplateBySlug(slug string) (Template, bool) {
	for _, t := range Templates {
		if t.Slug == slug {
			return t, true
		}
	}
	return Template{}, false
}

// ApplyTemplateInput turns a template into a task.
type ApplyTemplateInput struct {
	HouseholdID uuid.UUID
	Slug        string
	// AssetID is required for a template that needs one.
	AssetID *uuid.UUID
	// MeterID pairs with a meter-based template.
	MeterID  *uuid.UUID
	Timezone string
	// Overrides let the user adjust before applying, because the intervals in
	// the library are defaults rather than advice.
	IntervalDays   int
	MeterThreshold float64
}

// ApplyTemplate creates a task from a template.
func (s *Tasks) ApplyTemplate(ctx context.Context, in ApplyTemplateInput, taskCategoryID *uuid.UUID) (uuid.UUID, error) {
	tmpl, ok := TemplateBySlug(in.Slug)
	if !ok {
		return uuid.Nil, ErrNotFound
	}
	if tmpl.NeedsAsset && in.AssetID == nil {
		return uuid.Nil, badInput("this template needs an asset: " + tmpl.Title)
	}

	localTime, err := time.Parse("15:04", tmpl.LocalTime)
	if err != nil {
		localTime, _ = time.Parse("15:04", "09:00")
	}

	schedule := ScheduleInput{
		Kind:        tmpl.Kind,
		Timezone:    in.Timezone,
		LocalTime:   time.Duration(localTime.Hour())*time.Hour + time.Duration(localTime.Minute())*time.Minute,
		RRule:       tmpl.RRule,
		SeasonStart: tmpl.SeasonStart,
		SeasonEnd:   tmpl.SeasonEnd,
		Shift:       domain.ShiftNone,
	}

	interval := tmpl.IntervalDays
	if in.IntervalDays > 0 {
		interval = in.IntervalDays
	}
	threshold := tmpl.MeterThreshold
	if in.MeterThreshold > 0 {
		threshold = in.MeterThreshold
	}

	switch tmpl.Kind {
	case domain.KindAfterCompletion:
		schedule.IntervalDays = interval
	case domain.KindMeter:
		schedule.MeterIntervalDays = interval
		if in.MeterID == nil {
			return uuid.Nil, badInput("this template needs a meter: " + tmpl.Title)
		}
		if threshold <= 0 {
			return uuid.Nil, badInput("this template needs a positive meter threshold")
		}
		schedule.MeterConditions = []MeterConditionInput{
			{MeterID: *in.MeterID, Threshold: threshold},
		}
	case domain.KindOneTime:
		schedule.DueOn = time.Now()
	}

	task, err := s.Create(ctx, NewTaskInput{
		HouseholdID:    in.HouseholdID,
		TaskCategoryID: taskCategoryID,
		AssetID:        in.AssetID,
		Title:          tmpl.Title,
		Notes:          tmpl.Why,
		Schedule:       schedule,
	})
	if err != nil {
		return uuid.Nil, err
	}
	return task.ID, nil
}

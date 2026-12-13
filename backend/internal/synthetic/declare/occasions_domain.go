package declare

// Occasions fixtures (spec/occasions.yaml). They declare contacts only: the
// citing tests build households and card state through the product's own API
// and UI, with envelope names that carry the world's name prefix, so cleanup
// finds them.
func init() {
	RegisterNone("OCC-002", "the navigation and redirect test reads routes and tab state only; it provisions no rows")

	// A couple whose shared address will name another city than one member's
	// Location, a contact who will have no address, and one the user is not
	// sending to this year.
	Register(Declaration{
		Behavior: "OCC-018",
		Entities: []Entity{
			Contact("theo", Location("Denver, CO")),
			Contact("ana"),
			Contact("priya"),
			Contact("marcus"),
		},
	})

	// A contact in no household and a contact who will be in one.
	Register(Declaration{
		Behavior: "OCC-019",
		Entities: []Entity{
			Contact("solo"),
			Contact("member"),
		},
	})

	// One household to export with a stale address and one to leave out.
	Register(Declaration{
		Behavior: "OCC-020",
		Entities: []Entity{
			Contact("theo", Location("Denver, CO")),
			Contact("priya"),
		},
	})

	// A couple to put in a new household, one with a Location the address will
	// contradict, and a confirmed partner of one of them to be suggested.
	Register(Declaration{
		Behavior: "OCC-021",
		Entities: []Entity{
			Contact("theo", Location("Denver, CO")),
			Contact("ana"),
			Contact("sam", PartnerOf("theo")),
		},
	})

	Register(Declaration{
		Behavior: "OCC-022",
		Entities: []Entity{
			// theo's birthday puts a card on the Birthdays tab to measure.
			Contact("theo", BirthdayInDays(10)),
			Contact("priya"),
		},
	})

	// Two contacts who will share a household, and one with no address.
	Register(Declaration{
		Behavior: "OCC-023",
		Entities: []Entity{
			Contact("theo"),
			Contact("ana"),
			Contact("priya"),
		},
	})
}

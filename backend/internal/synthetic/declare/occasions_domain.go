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
			// theo's birthday puts a card on the Birthdays tab to measure, and
			// theo's Location will contradict the household address, so the
			// contact page shows the Location offer.
			Contact("theo", BirthdayInDays(10), Location("Denver, CO")),
			Contact("priya"),
			// A contact in no household, for the contact page's no-household
			// actions and the editor's join search.
			Contact("solo"),
		},
	})

	// A couple whose address will contradict theo's street-form Location, and
	// a contact with no Location and no household.
	Register(Declaration{
		Behavior: "OCC-024",
		Entities: []Entity{
			Contact("theo", Location("123 Example St, Denver, CO")),
			Contact("ana"),
			Contact("priya"),
		},
	})

	// A couple, one with a birthday; a household-of-one sent a card last
	// year; and a contact in no household.
	Register(Declaration{
		Behavior: "OCC-025",
		Entities: []Entity{
			Contact("theo", BirthdayInDays(40)),
			Contact("ana"),
			Contact("marcus"),
			Contact("priya"),
		},
	})

	// An existing household's two members, one with a Location its address
	// will contradict, and two contacts in no household who will join it.
	Register(Declaration{
		Behavior: "OCC-026",
		Entities: []Entity{
			Contact("arjun", Location("12 Example Rd, Denver, CO")),
			Contact("meera"),
			Contact("priya"),
			Contact("sol"),
		},
	})
}

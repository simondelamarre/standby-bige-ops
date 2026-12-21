package web

// texts are the page strings; the script reads the dynamic ones from data attributes.
type texts struct {
	DefaultTitle, DefaultMessage                    string
	NamedTitle, NamedMessage, DefaultReason         string
	Starting, Machines, App, ETA, Soon, Ready, Slow string
	Cap, Error, Sleep, Asleep, Button, Contact      string
	Progress                                        string
	// A deploy replaces the app (phase "updating").
	Updating, UpdatingTitle, UpdatingMessage string
	// Setup lines, shown with page.show_setup.
	SetupTitle, IdleRule, WakeVisit, WakeButton, Ranges, NoRanges string
	days                                                          map[string]string
}

// Day names a schedule day ("mon") in the page language.
func (t texts) Day(d string) string {
	if name, ok := t.days[d]; ok {
		return name
	}
	return d
}

func textsFor(lang string) texts {
	if lang == "en" {
		return texts{
			DefaultTitle:    "Waking the service up",
			DefaultMessage:  "This service went to sleep after a quiet spell. It is starting again, which usually takes a few minutes.",
			NamedTitle:      "Waking %s up",
			NamedMessage:    "%s went to sleep after a quiet spell. It is starting again, which usually takes a few minutes.",
			DefaultReason:   "To avoid wasting energy, this service sleeps when nobody uses it: less electricity, less heat to cool down, fewer resources used for nothing. It starts again as soon as someone needs it.",
			Starting:        "Starting up…",
			Machines:        "Starting the machines…",
			App:             "Starting the application…",
			ETA:             "About {s} left",
			Soon:            "Almost there…",
			Ready:           "Ready, reloading…",
			Slow:            "This is taking longer than usual; the page reloads by itself.",
			Cap:             "Automatic wake-up is paused for now.",
			Error:           "Start-up ran into a problem.",
			Sleep:           "Going to sleep…",
			Asleep:          "The stack is asleep. Press Start to wake it up.",
			Button:          "Start",
			Contact:         "Contact the team",
			Progress:        "Start-up progress",
			Updating:        "Update in progress; the page reloads by itself.",
			UpdatingTitle:   "Update in progress",
			UpdatingMessage: "A new version of this service is being installed. It is back in a few moments.",
			SetupTitle:      "How this stack sleeps",
			IdleRule:        "Goes to sleep after %s without traffic",
			WakeVisit:       "Wakes up on the first visit",
			WakeButton:      "Wakes up with the Start button",
			Ranges:          "Always up %s (%s, %s)",
			NoRanges:        "No awake hours: on demand only",
			days:            map[string]string{"mon": "Mon", "tue": "Tue", "wed": "Wed", "thu": "Thu", "fri": "Fri", "sat": "Sat", "sun": "Sun"},
		}
	}
	return texts{
		DefaultTitle:    "On rallume le service",
		DefaultMessage:  "Ce service s'était mis en veille faute de visites. Il redémarre, cela prend en général quelques minutes.",
		NamedTitle:      "On rallume %s",
		NamedMessage:    "%s s'était mis en veille faute de visites. Il redémarre, cela prend en général quelques minutes.",
		DefaultReason:   "Pour ne pas dépenser d'énergie pour rien, ce service se met en veille quand personne ne l'utilise : moins d'électricité, moins de chaleur à refroidir, moins de ressources gaspillées. Il se rallume dès qu'on en a besoin.",
		Starting:        "Démarrage en cours…",
		Machines:        "Démarrage des machines…",
		App:             "Lancement de l'application…",
		ETA:             "Encore environ {s}",
		Soon:            "Encore quelques instants…",
		Ready:           "C'est prêt, rechargement…",
		Slow:            "C'est plus long que prévu ; la page se recharge toute seule.",
		Cap:             "Le réveil automatique est en pause pour le moment.",
		Error:           "Le démarrage a rencontré un problème.",
		Sleep:           "Mise en veille en cours…",
		Asleep:          "La stack est en pause. Clique sur Démarrer pour la réveiller.",
		Button:          "Démarrer",
		Contact:         "Contacter l'équipe",
		Progress:        "Progression du démarrage",
		Updating:        "Mise à jour en cours ; la page se recharge toute seule.",
		UpdatingTitle:   "Mise à jour en cours",
		UpdatingMessage: "Une nouvelle version de ce service est en cours d'installation. Il revient dans quelques instants.",
		SetupTitle:      "Comment cette stack se met en pause",
		IdleRule:        "Mise en pause après %s sans trafic",
		WakeVisit:       "Réveil à la première visite",
		WakeButton:      "Réveil avec le bouton Démarrer",
		Ranges:          "Toujours allumée %s (%s, %s)",
		NoRanges:        "Pas de plage horaire : réveil à la demande",
		days:            map[string]string{"mon": "lun", "tue": "mar", "wed": "mer", "thu": "jeu", "fri": "ven", "sat": "sam", "sun": "dim"},
	}
}

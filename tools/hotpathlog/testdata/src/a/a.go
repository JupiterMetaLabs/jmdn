package a

type L struct{}

func (L) Info(args ...any)  {}
func (L) Debug(args ...any) {}
func (L) Warn(args ...any)  {}

func logger() L { return L{} }

type GPS struct{}

func Subscribe(gps GPS, topic string, h func())     {}
func SubscribeOnce(gps GPS, topic string, h func()) {}

type Host struct{}

func (Host) SetStreamHandler(proto string, h func()) {}

// wrap mirrors saferun.Stream: the handler literal sits inside another call.
func wrap(name string, h func()) func() { return h }

func good(h Host) {
	Subscribe(GPS{}, "t", func() { logger().Debug("per message, debug is fine") })
	logger().Info("lifecycle, not inside a handler")
	h.SetStreamHandler("p", wrap("p", func() { logger().Warn("warn is fine") }))
}

func bad(h Host) {
	Subscribe(GPS{}, "t", func() { logger().Info("per message") })                               // want "Info-level log on a message hot path"
	SubscribeOnce(GPS{}, "t", func() { logger().Info("per message") })                           // want "Info-level log on a message hot path"
	h.SetStreamHandler("p", wrap("p", func() { logger().Info("per stream, inside a wrapper") })) // want "Info-level log on a message hot path"
}

//jmdn:hotpath
func handle() {
	logger().Info("per message") // want "Info-level log on a message hot path"
	logger().Info("allowed")     //hotpath:ok first message of a round, bounded rate
}

// notMarked is a normal function: Info is fine here.
func notMarked() {
	logger().Info("lifecycle")
}

// Other logger constructors (messaging's broadcastLogger(), a package's
// Logger()) are loggers too.
func broadcastLogger() L { return L{} }

type pkgT struct{}

func (pkgT) Logger() L { return L{} }

var pkg pkgT

func otherConstructors() {
	Subscribe(GPS{}, "t", func() { broadcastLogger().Info("per block") }) // want "Info-level log on a message hot path"
	Subscribe(GPS{}, "t", func() { pkg.Logger().Info("per block") })      // want "Info-level log on a message hot path"
	Subscribe(GPS{}, "t", func() { broadcastLogger().Debug("fine") })
}

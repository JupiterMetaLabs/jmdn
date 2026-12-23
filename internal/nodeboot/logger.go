package nodeboot

import (
	log "gossipnode/logging"

	"github.com/JupiterMetaLabs/ion"
)

// mainLogger returns the node's main named logger, or nil if logging is not
// initialised. Same logger as the root package's mainLogger.
func mainLogger() *ion.Ion {
	logInstance, err := log.NewAsyncLogger().Get().NamedLogger(log.Main, "")
	if err != nil {
		return nil
	}
	return logInstance.GetNamedLogger()
}

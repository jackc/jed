// Announces that a dedicated worker started. It imports nothing, so a foreign-realm stress run spends
// its time constructing workers instead of loading the engine.
postMessage("started");

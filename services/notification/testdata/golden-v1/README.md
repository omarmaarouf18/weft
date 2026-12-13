Data written by the notification service of weft v1.0. `golden_test.go` checks that this version
still reads it and still writes the same layout. Never regenerate or edit these files: a v1.x
release must read everything v1.0 wrote (docs/COMPATIBILITY.md).

- `notification.extjson`: a notification document as stored in MongoDB (canonical Extended JSON).

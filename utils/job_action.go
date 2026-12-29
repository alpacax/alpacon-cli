package utils

// ExecLogsAction is the 'alpacon exec logs' follow-up for a submitted command. Only a UUID makes
// a command, since exec logs refuses any other JOB_ID; the description points at the web console otherwise.
func ExecLogsAction(commandID, description string) NextAction {
	if !IsUUID(commandID) {
		return NextAction{Description: description + ": alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"}
	}
	return NextAction{Command: "alpacon exec logs " + commandID, Description: description} // a UUID is one bare word in every shell
}

// ExecLogsWaitAction is ExecLogsAction for 'alpacon exec logs --wait', which follows a held command to its result.
func ExecLogsWaitAction(commandID, description string) NextAction {
	if !IsUUID(commandID) {
		return ExecLogsAction(commandID, description)
	}
	return NextAction{Command: "alpacon exec logs --wait " + commandID, Description: description}
}

// ExecPurposeAction is execPurposeAction for a command that is not the one just submitted.
func ExecPurposeAction(commandID, description string) NextAction {
	return execPurposeAction(commandID, description)
}

// execPurposeAction is the 'alpacon exec purpose' follow-up that answers the command's purpose demand,
// or says the CLI cannot answer it when the ID is not a UUID.
func execPurposeAction(commandID, description string) NextAction {
	if !IsUUID(commandID) {
		return NextAction{Description: "alpacon exec purpose refuses the ID the server returned, so this purpose request cannot be answered from the CLI"}
	}
	return NextAction{Command: "alpacon exec purpose " + commandID + " 'WHAT THIS COMMAND IS FOR'", Description: description}
}

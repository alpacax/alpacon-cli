package utils

// ExecLogsAction is the 'alpacon exec logs' follow-up for a submitted command. Only a UUID makes
// a command, since exec logs refuses any other JOB_ID; the description names the step otherwise.
func ExecLogsAction(commandID, description string) NextAction {
	return jobAction("alpacon exec logs", "", commandID, description, "with the command's ID")
}

// execPurposeAction is the 'alpacon exec purpose' follow-up that answers the command's purpose demand.
func execPurposeAction(commandID, description string) NextAction {
	return jobAction("alpacon exec purpose", " 'WHAT THIS COMMAND IS FOR'", commandID, description, "with the command's ID and the purpose")
}

func jobAction(command, args, commandID, description, byHand string) NextAction {
	if IsUUID(commandID) { // a UUID is one bare word in every shell
		return NextAction{Command: command + " " + commandID + args, Description: description}
	}
	return NextAction{Description: description + ": run '" + command + "' " + byHand}
}

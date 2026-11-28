# vhs demo of the tf wrapper — run from the repo root: vhs demo.tape
Output demo.gif

Set FontSize 17
Set Width 1100
Set Height 620
Set Padding 14
Set TypingSpeed 70ms
Set WaitTimeout 90s

Hide
# the target line reads the fake profile in demo/aws-config; any AWS settings
# from the recording shell are cleared so they can't show up in the gif
Type@5ms `export PATH="$PWD:$PATH" AWS_CONFIG_FILE="$PWD/demo/aws-config" AWS_PROFILE=prod && unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_VAULT AWS_REGION AWS_DEFAULT_REGION AWS_DEFAULT_PROFILE && cd demo && clear`
Enter
Show

# Terraform loads the aws provider at every step (it is in the config for the
# target line), which adds a few seconds of "waiting…" each time: those waits
# are cut with Hide/Show after a moment of spinner; the rest is real time.

# ---- apply: plan -> review tree -> approve -> live progress ----
Type "tf apply"
Sleep 400ms
Enter
Sleep 1s
Hide
Wait+Screen /Plan: \+9/
Show
Sleep 2.2s
Type "j"
Sleep 450ms
Type "j"
Sleep 450ms
Enter
Sleep 2.4s
Type "a"
Sleep 1.6s
Type "y"
Sleep 500ms
Hide
Wait+Screen /[1-9][0-9]*%/
Show
Wait+Screen /Apply complete/
Sleep 2s

# ---- plan with changes: expand every diff ----
Type "tf plan -var flavor=chocolate"
Sleep 400ms
Enter
Sleep 1s
Hide
Wait+Screen /Plan: ~4/
Show
Sleep 1.5s
Type "e"
Sleep 4s
Type "q"
Sleep 1.5s

# ---- destroy: review gate with red warning ----
Type "tf destroy"
Sleep 400ms
Enter
Sleep 1s
Hide
Wait+Screen /Destroy plan/
Show
Sleep 1.8s
Type "a"
Sleep 2s
Type "y"
Sleep 500ms
Hide
Wait+Screen /[1-9][0-9]*%/
Show
Wait+Screen /Destroy complete/
Sleep 2.2s

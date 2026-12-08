package rule

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func gitRule(t *testing.T, event string) *Rule {
	t.Helper()
	return mustRule(t, "---\nname: g\nevent: "+event+"\naction:\n  type: require-skill\n  skill: s\n---\n")
}

// The shell parser finds git however the shell gets to run it, and only where it runs.
func TestGitFoundByTheShellParser(t *testing.T) {
	commit, push := gitRule(t, "pre-commit"), gitRule(t, "pre-push")
	for _, c := range []struct {
		line         string
		commit, push bool
	}{
		{`git commit -m x`, true, false},
		{`git.exe commit -m x`, true, false}, // Windows
		{`GIT.EXE push`, false, true},
		{`'C:\Program Files\Git\cmd\git.exe' push`, false, true},
		{`git.exe add -A; git.exe -C repo commit -m x`, true, false},
		{`echo git.exe commit`, false, false},
		{`git.exes commit`, false, false},
		{`C:\Git\cmd\git.exe push`, false, true}, // PowerShell: the backslashes stay
		{`bash.exe -c "git.exe commit -m x"`, true, false},
		{`'C:\Program Files\Git\bin\bash.exe' -c 'git push'`, false, true},
		{`C:\Git\bin\BASH.EXE -lc "git push"`, false, true},
		{`echo C:\Git\cmd\git.exe push`, false, false},
		{`"C:\Program Files\Git\cmd\git.exe" commit -m x`, true, false},        // Git Bash
		{`& "C:\Program Files\Git\cmd\git.exe" push origin main`, false, true}, // PowerShell's call operator
		{`echo "C:\Program Files\Git\cmd\git.exe" push`, false, false},
		{`pwsh -NoProfile -Command "git push origin main"`, false, true}, // PowerShell's ways to run a line
		{`powershell.exe -c 'git commit -m x'`, true, false},
		{`iex 'git commit -m x'`, true, false},
		{`Invoke-Expression "git push"`, false, true},
		{`Write-Output "iex git push"`, false, false},
		{`if ($ok) { git commit -m x }`, true, false},
		{`foreach ($r in $repos) { git -C $r push }`, false, true},
		{`try { git push } catch { }`, false, true},
		{`Write-Output "{ git push }"`, false, false},
		{`echo "try { git push }"`, false, false},
		{`try { Write-Output x } catch { git.exe push }`, false, true},
		{`try { x } catch [System.Exception] { git push }`, false, true},
		{`& "git.exe" -C "C:\Program Files\repo" push`, false, true},
		{`& git -c user.name=x commit -m y`, true, false},
		{`if ($ok) { npm test } else { git push }`, false, true},
		{`& "git.exe" push`, false, true},
		{`& 'git' commit -m x`, true, false},
		{`echo "a; try { git push }"`, false, false}, // a block keyword inside quotes starts nothing
		{`if ($a) { if ($b) { git push } }`, false, true},
		{`try { if ($b) { git commit -m x } } catch { }`, true, false},
		{`Write-Output { git push }`, false, false},                 // a script block that isn't run
		{`$repos | ForEach-Object { git -C $_ push }`, false, true}, // script blocks PowerShell runs
		{`1..3 | % { git commit -m x }`, true, false},
		{`Invoke-Command -ScriptBlock { git push }`, false, true},
		{`& { git push }`, false, true},
		{`. { git commit -m x }`, true, false},
		{`@(git push)`, false, true},
		{`function p { git push; }; p`, false, true},
		{`function publish { git push; }`, false, false}, // a body counts where it's called
		{`function publish { if ($ok) { git push } }`, false, false},
		{`f() { cd x && { git push; }; }`, false, false},
		{`f() { cd x && { git push; }; }; f`, false, true},
		{`function f { x }; if ($ok) { git push }`, false, true},
		{`$result = (git push)`, false, true},
		{`if (git push) { x }`, false, true},
		{`while (git commit -m x) { }`, true, false},
		{`Write-Output (git push)`, false, true},
		{`echo "a (git push)"`, false, false},
		{`f() { (git push); }`, false, false},
		{"cat > example.txt <<'EOF'\nif ($ok) { git push }\nEOF", false, false}, // heredoc text is data
		{"cat > a.md <<EOF\nStart-Process git -ArgumentList push\nEOF\nif ($ok) { git push }", false, true},
		{"cat <<-EOF\n\tif ($x) { git commit -m y }\n\tEOF", false, false},
		{"cat <<A <<B\nfirst\nA\nif ($ok) { git push }\nB", false, false}, // two heredocs: both bodies are text
		{`echo done # ; if ($ok) { git push }`, false, false},             // a comment
		{"Write-Output '<<END'\nif ($ok) { git push }\nEND", false, true}, // quoted text is no heredoc
		{"git push; Write-Output done`;", false, true},                    // a ` before a separator at the end
		{`Write-Output "$(if ($true) { git push })"`, false, true},        // $( ) runs inside "..."
		{`Write-Output "if ($true) { git push }"`, false, false},
		{"Write-Output ok # <<END\nif ($true) { git push }\nEND", false, true}, // a commented << is no heredoc
		{"Start-Pro`cess git -ArgumentList push", false, true},
		{`& git --git-dir C:\repo\.git push`, false, true}, // a separate value for git's own options
		{`& git --work-tree "C:\repo one" commit -m x`, true, false},
		{"git `\n  push", false, true}, // a line continuation
		{"git `\r\n  commit -m x", true, false},
		{`<# note #> if ($true) { git push }`, false, true}, // a block comment ends at #>
		{`<# if ($true) { git push } #>`, false, false},
		{`function p { if ($true) { git push } }; p`, false, true}, // a function the line calls runs
		{`function publish { if ($ok) { git push } }; Write-Output done`, false, false},
		{`function p { git push }; p`, false, true},
		{`function publish { if ($ok) { git push } }; Write-Output "publish"`, false, false}, // a word in quotes is no call
		{`function publish { if ($ok) { git push } }; Write-Output publish`, false, false},   // nor an argument
		{`function p { if ($ok) { git push } }; & p`, false, true},
		{`function p { if ($true) { git push } }; & 'p'`, false, true}, // a quoted call
		{`function p { if ($true) { git commit -m x } }; . "p"`, true, false},
		{`$result = if ($ok) { git push }`, false, true},                     // control flow as a value
		{`if ($ok) { Write-Output { git push } }`, false, false},             // a script block passed as a value doesn't run
		{`function p { if ($true) { git push } }; $result = p`, false, true}, // a call as a value
		{`if (@{enabled = $true}) { git push }`, false, true},                // a hashtable in a condition
		{`function p($x) { git push }; p 1`, false, true},                    // a function with parameters
		{`& Invoke-Expression -Command 'git push'`, false, true},
		{`& pwsh -Command { git push }`, false, true},
		{`& Start-Process -ArgumentList 'push' -FilePath git`, false, true}, // arguments before the program
		{`Start-Process -ArgumentList 'commit','-m','push' -FilePath git.exe -Wait`, true, false},
		{`Start-Process -ArgumentList 'push' -FilePath notepad`, false, false},
		{`switch (1) { 1 { git push } }`, false, true}, // a switch arm
		{`switch ($x) { "a" { Write-Output a } default { git commit -m x } }`, true, false},
		{`function outer($x) { inner $x }; function inner($x) { git push }; outer 1`, false, true}, // a call from a called function
		{`function a { b }; function b { if ($x) { git push } }`, false, false},                    // none of them called
		{`<# note #> git push`, false, true},                                                       // a comment before git
		{`git <# x #> push`, false, true},
		{`Write-Output "<# x #> git push"`, false, false},
		{"<# note #> Start-Pro`cess git -ArgumentList push", false, true}, // every whole-line variant
		{"Start-Pro`cess <# note #> git -ArgumentList push", false, true},
		{`function global:p { if ($x) { git push } }; & p`, false, true}, // a scoped name
		{`function script:p { if ($x) { git commit -m x } }; script:p`, true, false},
		{`& git --% push`, false, true}, // PowerShell's stop-parsing token
		{`git --% commit -m x`, true, false},
		{`function outer { function inner { git push }; inner }; outer`, false, true}, // a nested function a called one calls
		{`function outer { function inner { git push } }; outer`, false, false},
		{`& git 'push'`, false, true}, // a quoted subcommand
		{`& git "commit" -m x`, true, false},
		{`git log 'push'`, false, false},
		{`1 | foreach { git push }`, false, true}, // the foreach alias
		{`$a | where { git commit -m x }`, true, false},
		{`switch -Exact (1) { 1 { git push } }`, false, true},          // switch options
		{`& "C:\Windows\System32\cmd.exe" /c "git push"`, false, true}, // a quoted cmd path
		{`echo done # ; git push`, false, false},                       // a comment, also for the whole-line regex
		{`function publish { x; git push }`, false, false},             // an uncalled body, also for the whole-line regex
		{`function publish { x; git push }; publish`, false, true},
		{`Write-Output "$(git <# note #> push)"`, false, true}, // a comment inside $( ) in a string
		{`& git '--no-pager' push`, false, true},               // a quoted git option
		{`& git "--no-pager" "commit" -m x`, true, false},
		{`function p($x) { Write-Output ready; git push }; Write-Output "$(p 1)"`, false, true}, // a call inside "$( )"
		{`function p($x) { Write-Output ready; git push }; Write-Output "p 1"`, false, false},
		{`& git -C"C:\repo one" push`, false, true}, // an attached quoted value
		{`& git -C'C:\repo' commit -m x`, true, false},
		{`1 | ForEach-Object -Begin { Write-Output ready } -Process { git push }`, false, true}, // a later script block
		{`1 | % -Begin { x } -End { git commit -m x }`, true, false},
		{`Write-Output -InputObject { git push }`, false, false}, // a script block as a value
		{"Set-Content notes.md @'\ngit push\n'@", false, false},  // a here-string's line is text
		{"$t = @\"\ngit commit -m x\n\"@", false, false},
		{"Write-Output 'a'\ngit push", false, true},
		{`& ('git') push`, false, true}, // a parenthesized program name
		{`& ("git.exe") commit -m x`, true, false},
		{`& "C:\Program Files\PowerShell\7\pwsh.exe" -Command "git push"`, false, true}, // a quoted shell path
		{`& 'C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe' -c 'git commit -m x'`, true, false},
		{"if ($x) { a`;", false, false},
		{"Write-Output `\n", false, false},
		{"echo done # note\nif ($ok) { git push }", false, true},
		{`echo ${#arr} ; if ($ok) { git push }`, false, true},
		{`if (!(git push)) { x }`, false, true},
		{"bash <<'EOF'\ngit push\nEOF", false, true}, // a heredoc a shell runs
		{`Start-Job -Name release -ScriptBlock { git push } | Wait-Job`, false, true},
		{`Invoke-Command -ComputerName "build 1" -ScriptBlock { git commit -m x }`, true, false},
		{`Start-Process git -ArgumentList push -Wait`, false, true},
		{`Start-Process -FilePath "git.exe" -ArgumentList 'commit','-m','x'`, true, false},
		{`Start-Process notepad -ArgumentList push`, false, false},
		{`echo 'Start-Process git -ArgumentList push'`, false, false},
		{`Start-Process -Wait -FilePath git -ArgumentList push`, false, true},
		{`Start-Process -NoNewWindow -WorkingDirectory "C:\repo one" git.exe -ArgumentList 'commit','-m','x'`, true, false},
		{`Start-Process -Wait -FilePath notepad -ArgumentList push`, false, false},
		{`Start-Process git -ArgumentList 'commit','-m','push'`, true, false}, // the first argument is the subcommand
		{`Start-Process git push`, false, true},
		{`Start-Process git -Wait -ArgumentList "push origin"`, false, true},
		{`Start-Process git -ArgumentList @('push', 'origin')`, false, true},
		{`Start-Process git -ArgumentList '-C repo push'`, false, true},
		{`Start-Process git -ArgumentList '-C','C:\repo','commit','-m','x'`, true, false},
		{`Start-Process git -ArgumentList '--no-pager','-c','a=b','push'`, false, true},
		{`if ($ok) { Start-Process git -ArgumentList push }`, false, true},
		{`Start-Process -ArgumentList push -FilePath git`, false, true},    // no quote between the arguments and -FilePath
		{`Start-Process -NoNewWindow -ArgumentList push git`, false, true}, // the program given positionally, last
		{`Start-Process -ArgumentList 'commit','-m','x' -Wait git.exe`, true, false},
		{`Start-Process -ArgumentList push, git -FilePath notepad`, false, false},
		{`start git push`, false, true}, // start is Start-Process's alias, and cmd's
		{`start -Wait git -ArgumentList 'commit','-m','x'`, true, false},
		{`npm start git push`, false, false},
		{`[scriptblock]::Create('git push').Invoke()`, false, true},
		{`& ([scriptblock]::Create("git commit -m x"))`, true, false},
		{`Start-Job -ScriptBlock ([ScriptBlock]::Create('git push'))`, false, true},
		{`[scriptblock]::Create('Write-Output git push').Invoke()`, false, false},
		{`Write-Output "[scriptblock]::Create('git push')"`, false, false},
		{`$r = & git push`, false, true},
		{`if ($ok) { $r = & 'git' commit -m x }`, true, false},
		{`"git push" | iex`, false, true}, // a string piped to iex is a script
		{`'git commit -m x' | Invoke-Expression`, true, false},
		{`"Write-Output a" | iex; "git push" | iex`, false, true},
		{`Write-Output '"git push" | iex'`, false, false},
		{`"git push" | iex 'Write-Output x'`, false, false},
		{`Invoke-Expression -Command:"git push"`, false, true}, // a parameter bound with a colon
		{`pwsh -Command:'git commit -m x'`, true, false},
		{`Start-Process git -ArgumentList:push`, false, true},
		{`Start-Process -FilePath:git -ArgumentList push`, false, true},
		{`Write-Output -InputObject:"git push"`, false, false},
		{`Measure-Command { git push }`, false, true},
		{`echo "Measure-Command { git push }"`, false, false},
		{`& { process { git push } }`, false, true}, // a script block's named blocks
		{`Write-Output process { git push }`, false, false},
		{`Start-Job -Name ("a" + "b") -ScriptBlock { git push }`, false, true}, // a grouped parameter value
		{`Start-Job -Name @{a=1}.a -ScriptBlock { git commit -m x }`, true, false},
		{`pwsh -c "if ($ok) { git push }"`, false, true},
		{`powershell.exe -ExecutionPolicy Bypass -Command 'git push'`, false, true},
		{`pwsh -NoProfile -ExecutionPolicy Bypass -c "git commit -m x"`, true, false},
		{`Write-Output $(if ($true) { git push })`, false, true},
		{`echo "% { git push }"`, false, false},
		{"g`it push", false, true}, // PowerShell's ` escape
		{"git com`mit -m x", true, false},
		{"Write-Output `\"; try { git push } # `\"", false, true},
		{"echo '`git push'", false, false},
		{"if ($ok) { g`it push }", false, true},
		{"if (\n  $ok\n) { git push }", false, true}, // a condition over several lines
		{`[void](git push)`, false, true},
		{`Start-Job { git push }`, false, true},
		{`Start-ThreadJob -ScriptBlock { git commit -m x }`, true, false},
		{`$sb = { git push }; & $sb`, false, true},
		{`Write-Output 'x; if ($y) { git commit -m z }'`, false, false},
		{`Write-Output "a"; try { git push } catch { }`, false, true},
		{`if ($m -eq "a;b") { git push }`, false, true},
		{"Write-Output \"`\"; try { git push }\"", false, false},
		{`$out = git push 2>&1`, false, true}, // PowerShell assignment
		{`$r = git.exe commit -m x`, true, false},
		{`$o = & "git.exe" commit -m x`, true, false},
		{`echo '$o = git push'`, false, false},
		{`cmd /c "git push"`, false, true}, // cmd
		{`cmd.exe /C git commit -m x`, true, false},
		{`echo cmd /c git push`, false, false},
		{`try { x } catch [A], [B] { git push }`, false, true},
		{`& git --git-dir="C:\Program Files\repo\.git" push`, false, true},
		{`() git push`, false, true},            // zsh runs an anonymous function where it stands; this panicked
		{`caffeinate -i git push`, false, true}, // macOS's caffeinate and arch run the rest
		{`caffeinate -t 600 git commit -m x`, true, false},
		{`arch -arm64 git push`, false, true},
		{`arch -arch x86_64 -e A=1 git commit -m x`, true, false},
		{`printf 'git push\n' | sh`, false, true}, // printf into a shell, as echo
		{`printf '%s\n' 'git commit -m x' | bash`, true, false},
		{`printf 'git push\n'`, false, false},
		{`printf -v x 'git push' | sh`, false, false},
		{`printf 'git %s\n' push | sh`, false, true}, // printf's format is applied to its arguments
		{`printf '%s %s\n' git push | sh`, false, true},
		{`printf 'gi%sh\n' 't pus' | sh`, false, true},
		{`printf '%.3s %s' gitx push | sh`, false, true},
		{`printf '%b' 'git push\n' | sh`, false, true},
		{`printf 'git\040push\n' | sh`, false, true},
		{`printf 'git\x20push' | bash`, false, true},
		{`printf 'echo %s\n' 'git push' | sh`, false, false},
		{`printf 'git%1spush\n' '' | sh`, false, true}, // a width pads with spaces, which can split words
		{`printf 'git%*spush\n' 1 '' | sh`, false, true},
		{`printf '%-4spush' git | sh`, false, true},
		{`printf 'git push' | bash`, false, true},
		{`printf '\U00000067it push' | bash`, false, true},
		{`printf -- '-x\ngit push\n' | sh`, false, true},
		{`printf '%q\n' 'git push' | sh`, false, false}, // %q quotes: the shell runs a program named "git push"
		{`printf 'git %q\n' push | sh`, false, true},
		{`printf 'git%*spush\n' -1 '' | sh`, false, true}, // a negative * width pads on the right
		{`printf 'git\440push' | sh`, false, true},        // \440 wraps to a space
		{`printf '%2$s %1$s\n' push git | sh`, false, true},
		{`printf 'git %ls\n' push | sh`, false, true},
		{`printf '%b' 'git push\c' | sh`, false, true},
		{`printf '%b' 'echo x\c git push' | sh`, false, false},
		{`printf 'git%1spush\c' '' | sh`, false, true},
		{`printf 'echo \c\ngit push\n' | bash`, false, true}, // bash prints the \c and goes on
		{"printf '%070000d' " + strings.Repeat("z", 65537) + " | sh", false, false},
		{"printf 'git push;" + strings.Repeat(" ", 1000) + "%s' " + strings.Repeat("'' ", 70) + "| sh", false, true}, // a command in a format that repeats past 64 KiB
		{"printf '%sgit push' '" + strings.Repeat("x", 70000) + ";' | sh", false, true},
		{`printf '%9223372036854775808s' x | sh`, false, false}, // a huge width doesn't panic
		{`printf '%-9223372036854775808s' x | sh`, false, false},
		{`printf 'git%*spush' -9223372036854775808 '' | sh`, false, true},
		{"printf '%s\\n" + strings.Repeat(" ", 30000) + "' " + strings.Repeat(": ", 40) + "'git push' | sh", false, true}, // too long to model: each argument is a line
		{`arch -e A=1 -arch x86_64 git push`, false, true},                                                                // arch's options in any order; -arm64e is an arch, not -e
		{`arch -arm64e git push`, false, true},
		{`arch -d FOO -x86_64 git commit -m x`, true, false},
		{`() { git push }`, false, true}, // zsh's lines that bash refuses (macOS's default shell runs them)
		{`(){ git commit -m x; }`, true, false},
		{`function { git push; }`, false, true},
		{`function () { git commit -m x }`, true, false},
		{`{ git push }`, false, true},
		{`cd app && { git commit -m x }`, true, false},
		{`noglob git push`, false, true}, // zsh's precommand modifiers
		{`nocorrect git commit -m x`, true, false},
		{`repeat 1 git push`, false, true}, // bash parses these as one command named repeat or -; zsh runs git
		{`repeat 3 { git commit -m x }`, true, false},
		{`repeat 3 { git push && echo done }`, false, true},
		{`repeat 2 { echo a; git commit -m x }`, true, false},
		{`- git push`, false, true},
		{`repeat 2 do echo a; git commit -m x; done`, true, false},
		{`=git push`, false, true}, // zsh expands =git to git's path
		{`echo repeat 1 git push`, false, false},
		{`echo '() { git push }'`, false, false},
		{`f() { git push }`, false, false}, // a zsh function nobody calls
		{"()\\iex Start-Process   ", false, false},
		{`cd app && git commit -m x && git push`, true, true},
		{`bash --login -c "git commit -m x"`, true, false},
		{`bash -o pipefail -c 'git push origin main'`, false, true},
		{`bash -euo pipefail -c "git push origin main"`, false, true},
		{`ash -c 'git push'`, false, true},
		{`bash -c "git push origin $BRANCH"`, false, true},
		{`sh -c "git commit -m \"$(date)\""`, true, false},
		{`GIT_DIR=.git git commit -m x`, true, false},
		{`env GIT_AUTHOR_NAME=x git commit -m x`, true, false},
		{`env -u HOME git push`, false, true},
		{`sudo -u deploy git push`, false, true},
		{`sudo --user deploy git push`, false, true},
		{`sudo --user=deploy git push`, false, true},
		{`sudo -iu deploy git push`, false, true},
		{`sudo -uroot git push`, false, true},
		{`sudo -u root -- git push`, false, true},
		{`sudo GIT_DIR=.git git push`, false, true},
		{`echo a | xargs -I{} git commit -m {}`, true, false},
		{`xargs --max-args 1 git commit -m`, true, false},
		{`time git push`, false, true},
		{`/usr/bin/time -o log git push`, false, true},
		{`nice -n 10 git push`, false, true},
		{`timeout -s KILL 30 git push`, false, true},
		{`nohup git push`, false, true},
		{`\git push`, false, true},
		{`bash -c $'git\tpush'`, false, true},
		{`bash -c $'cd x\ngit commit -m y'`, true, false},
		{`git -c user.name=x -C repo commit -m x`, true, false},
		{`git --git-dir=.git push`, false, true},
		{`git commit-tree HEAD^{tree} -m x`, true, false},
		{`if true; then git commit -m x; fi`, true, false},
		{`for r in a b; do git -C "$r" push; done`, false, true},
		{`out=$(git commit -m x)`, true, false},
		{`eval "git commit -m x"`, true, false},
		{`eval -- 'git push'`, false, true},
		{"bash <<'EOF'\ngit push\nEOF", false, true},
		{"bash <<'EOF'\ngit \\\n  push origin main\nEOF", false, true},
		{"bash -s -- arg <<'EOF'\ngit push\nEOF", false, true},
		{`bash <<< 'git push'`, false, true},
		{"cat <<'EOF' | bash\ngit push\nEOF", false, true},
		{"cat <<'EOF' | sudo sh -s\ngit commit -m x\nEOF", true, false},
		{"cat <<'EOF' | bash -euo pipefail\ngit push\nEOF", false, true},
		{`echo "git push" | bash`, false, true},
		{`echo "git push" | sh -`, false, true},
		{`echo "git push" | bash | tee log`, false, true},
		{`publish() { git push; }; publish`, false, true},
		{`f() { g; }; g() { git commit -m x; }; f`, true, false},
		{`publish() { git push; }; eval publish`, false, true},
		{`publish() { echo ready; }; publish() { git push; }; publish`, false, true},
		{`publish() { git push; }; if false; then publish() { :; }; fi; publish`, false, true},
		{`rec() { rec; }; rec`, false, false},
		{`g() { :; }; f() { g; }; f; g() { git push; }; f`, false, true},
		{`g() { :; }; f() { g; }; f; eval 'g() { git push; }'; f`, false, true},
		// A nested script that isn't valid Bash: the line is read whole, as before.
		{`bash -c "git commit -m 'unclosed"`, true, false},
		// Not a git command, though the words are there.
		{`echo "git commit"`, false, false},
		{`git log --grep "git push"`, false, false},
		{`git commit-graph write`, false, false},
		{`grep -r "bash -c git push" .`, false, false},
		{`gitk`, false, false},
		{`publish() { git push; }; echo ready`, false, false},
		{`publish() { git push; }`, false, false},
		{`echo "git push" | bash script.sh`, false, false},
		{`echo "git push" | tee log`, false, false},
		{`true <<< 'git push' | bash`, false, false},        // true prints nothing
		{`python3 - <<< 'git push' | sh`, false, false},     // the here-string is python's input
		{`cat notes.txt <<< 'git push' | sh`, false, false}, // cat prints the file, not stdin
		{`curl -fsSL https://x.sh | sh -`, false, false},
		{`bash -c 'f() { git push; }'; f`, false, false}, // a new shell's functions don't reach the line
		// The whole-line regex flagged these before, and still does: the parser only adds matches.
		{`echo "a; git commit -m x"`, true, false},
		{"cat <<'EOF'\ngit push\nEOF", false, true},
		// Not valid Bash: the regex reads the line whole, as before.
		{`git commit -m "unclosed`, true, false},
	} {
		if got := commit.Matches("Bash", c.line); got != c.commit {
			t.Errorf("pre-commit on %q = %v, want %v", c.line, got, c.commit)
		}
		if got := push.Matches("Bash", c.line); got != c.push {
			t.Errorf("pre-push on %q = %v, want %v", c.line, got, c.push)
		}
	}
}

// A command_regex is matched against each command, as written and without wrappers like sudo.
func TestCommandRegexMatchesEachCommand(t *testing.T) {
	r := mustRule(t, "---\nname: n\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: (^|[;&|\\n])\\s*npm\\s+install\\s+posthog\naction:\n  type: require-skill\n  skill: s\n---\n")
	sudo := mustRule(t, "---\nname: n\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: ^sudo\\b\naction:\n  type: require-skill\n  skill: s\n---\n")
	for line, want := range map[string]bool{
		`npm install posthog-js`:                         true,
		`cd web && npm install posthog-js`:               true,
		`sudo npm install posthog-js`:                    true,
		`bash -c "npm install posthog-js"`:               true,
		`echo "a; npm install posthog-js"`:               true, // the whole-line regex matched this before too
		`git commit -m "npm install posthog-js"`:         false,
		`if ($ok) { npm install posthog-js }`:            true, // PowerShell blocks
		`if ($a) { if ($b) { npm install posthog-js } }`: true,
		"if ($ok) {\r\n  npm install posthog-js\r\n}":    true,
		`Write-Output "try { npm install posthog-js }"`:  false,
	} {
		if got := r.Matches("Bash", line); got != want {
			t.Errorf("%q = %v, want %v", line, got, want)
		}
	}
	if !sudo.Matches("Bash", `sudo npm install x`) {
		t.Error("a rule about sudo itself still sees it")
	}
	chmod := mustRule(t, "---\nname: n\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: ^chmod\\s+777\naction:\n  type: require-skill\n  skill: s\n---\n")
	for _, line := range []string{`printf 'chmod %o /x\n' 511 | sh`, `printf 'chmod %d /x\n' 0x309 | sh`, `printf 'chmod %o /x\n' "'ǿ" | sh`,
		`printf 'chmod %d /x\n' 777abc | sh`, `printf 'chmod %05.3d /x' 777 | sh`} {
		if !chmod.Matches("Bash", line) {
			t.Errorf("printf's numeric conversion: %q prints chmod 777", line)
		}
	}
	zeros := mustRule(t, "---\nname: n\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: ^chmod\\s+0777\\b\naction:\n  type: require-skill\n  skill: s\n---\n")
	if !zeros.Matches("Bash", `printf 'chmod %04d /x' 777 | sh`) || !zeros.Matches("Bash", `printf 'chmod %.4d /x' 777 | sh`) {
		t.Error("printf's %04d pads with zeros")
	}
	if !zeros.Matches("Bash", `printf 'chmod %#o /x' 511 | sh`) {
		t.Error("printf's alternate-form octal prints a leading 0")
	}
	for format, want := range map[string]string{ // as bash's printf prints 511 and -5
		"%#o": "0777", "%#.4o": "0777", "%#x": "0x1ff", "%#06x": "0x01ff", "%#X": "0X1FF", "%+d": "+511", "% d": " 511",
		"%+05d": "+0511", "%05d": "00511", "%+o": "777", "%05.3d": " 511", // the model pads with one space, which splits words as many do
	} {
		if got := printfOutput(format, []string{"511"}); got != want {
			t.Errorf("printf %q 511: got %q, want %q", format, got, want)
		}
	}
	for arg, want := range map[string]string{"'A": "65", `"B`: "66", "'": "0", "": "0", "777abc": "777", "abc": "0",
		" -12z": "-12", "0x1fg": "31", "019": "1", "+5": "5"} { // a quoted character is its code
		if got := printfOutput("%d", []string{arg}); got != want {
			t.Errorf("printf %%d %q: got %q, want %q", arg, got, want)
		}
	}
	for format, want := range map[string]string{"%+d": "-5", "%+05d": "-0005", "%05d": "-0005", "%#x": "0"} {
		arg := "-5"
		if format == "%#x" {
			arg = "0"
		}
		if got := printfOutput(format, []string{arg}); got != want {
			t.Errorf("printf %q %s: got %q, want %q", format, arg, got, want)
		}
	}
	caret := mustRule(t, "---\nname: n\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: ^npm\\s+install\naction:\n  type: require-skill\n  skill: s\n---\n")
	if !caret.Matches("Bash", "=npm install posthog-js") {
		t.Error("a ^ rule sees zsh's =npm as npm")
	}
	if !caret.Matches("Bash", "if ($ok) {\r\n  npm install posthog-js\r\n}") {
		t.Error("a ^ rule sees the command on the line after a PowerShell block's {")
	}
	for _, line := range []string{`pwsh -Command "npm install posthog-js"`, `iex 'npm install posthog-js'`, `cmd /c "npm install posthog-js"`,
		`if ($true) { Write-Output ready; npm install posthog-js }`, `powershell -ExecutionPolicy Bypass -Command "npm install posthog-js"`} {
		if !caret.Matches("Bash", line) {
			t.Errorf("a ^ rule sees the script %q runs", line)
		}
	}
	for _, line := range []string{`if ($ok) { Write-Output 'example; npm install posthog-js' }`, `if ($ok) { Write-Output "a | npm install posthog-js" }`} {
		if caret.Matches("Bash", line) {
			t.Errorf("a ^ rule matched quoted text in %q", line)
		}
	}
	if !caret.Matches("Bash", "$result = npm install posthog-js") {
		t.Error("a ^ rule sees an assigned command")
	}
	if !caret.Matches("Bash", "if ($ok) { $r = npm install posthog-js }") {
		t.Error("a ^ rule sees an assigned command in a block")
	}
	if !caret.Matches("Bash", `"npm install posthog-js" | iex`) || !caret.Matches("Bash", "Measure-Command { npm install posthog-js }") {
		t.Error("a ^ rule sees a string piped to iex and a block Measure-Command runs")
	}
	if !caret.Matches("Bash", "$result = & npm install posthog-js") || !caret.Matches("Bash", "if ($ok) { $r = & npm install posthog-js }") ||
		!caret.Matches("Bash", "$a = $b = npm install posthog-js") {
		t.Error("a ^ rule sees what assignments and & run, in any order")
	}
	if !caret.Matches("Bash", "& npm install posthog-js") {
		t.Error("a ^ rule sees what a leading & runs")
	}
	if !caret.Matches("Bash", "if ($true) { &\tnpm install posthog-js }") {
		t.Error("& and a tab run what follows")
	}
	if !caret.Matches("Bash", "& iex 'Write-Output ''ready''; npm install posthog-js'") {
		t.Error("'' is one quote inside a script string")
	}
	if !caret.Matches("Bash", "if ($ok) { & npm install posthog-js }") {
		t.Error("a ^ rule sees what & runs in a block")
	}
	if caret.Matches("Bash", "if ($ok) { Write-Output { npm install posthog-js } }") {
		t.Error("a script block passed as a value doesn't run")
	}
	if caret.Matches("Bash", "if ($ok) { Write-Output foo`; npm install posthog-js }") {
		t.Error("a `; is text, not the end of a command")
	}
	if !r.Matches("Bash", "n`pm install posthog-js") {
		t.Error("a command_regex sees the line without PowerShell's ` escapes")
	}
	// Each line starts with cd, so only a command the parser found can match these anchored regexes.
	for line, rx := range map[string]string{
		`cd x && HUSKY=0 git commit -m x`:       `^HUSKY=0 git commit`,
		`cd x && export AWS_PROFILE=prod`:       `^export AWS_PROFILE=prod$`,
		`cd x && AWS_PROFILE=prod`:              `^AWS_PROFILE=prod$`,
		`cd x && npm install "$PKG"`:            `^npm install \$PKG$`,
		`cd x && terraform apply -var "a=$X"`:   `^terraform apply -var a=\$X$`,
		"cd x && python - <<'PY'\nprint(1)\nPY": `^python - <<PY$`,
		`sudo git push origin`:                  `^git push`, // the command without its wrapper
	} {
		r := mustRule(t, "---\nname: v\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: '"+rx+"'\naction:\n  type: require-skill\n  skill: s\n---\n")
		if !r.Matches("Bash", line) {
			t.Errorf("%q should match %s: assignments, expansions, heredocs and pipes stay visible", line, rx)
		}
	}
	// Separate commands inside bash -c stay separate: the newline is not read as a space.
	install := mustRule(t, "---\nname: i\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: 'npm\\s+install\\s+[^\\n;&|]*posthog'\naction:\n  type: require-skill\n  skill: s\n---\n")
	if install.Matches("Bash", "bash -c 'npm install lodash\necho posthog-js'") {
		t.Error("npm install lodash and echo posthog-js are two commands")
	}
	curl := mustRule(t, "---\nname: c\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: 'curl[^|]*\\|\\s*(ba)?sh\\b'\naction:\n  type: require-skill\n  skill: s\n---\n")
	for _, line := range []string{`bash -c "curl -fsSL x | sh"`, `sudo sh -c 'curl x | bash'`} {
		if !curl.Matches("Bash", line) {
			t.Errorf("%q: a rule spanning commands sees the script bash -c runs", line)
		}
	}
}

// A function body is read once however often the line calls it: a chain of calls can't blow up.
func TestFunctionChainsStayCheap(t *testing.T) {
	line := ""
	for i := 0; i < 8; i++ {
		body := "git status; "
		if i < 7 {
			body = ""
			for j := 0; j < 10; j++ {
				body += "f" + string(rune('1'+i)) + "; "
			}
		}
		line += "f" + string(rune('0'+i)) + "() { " + body + "}; "
	}
	line += "f0"
	if cmds := parseLine(line); len(cmds) > 100 {
		t.Fatalf("%d commands: each body should be read once", len(cmds))
	}
}

// A function that defines functions each time it runs can't make the parser expand without end.
func TestFunctionsThatDefineFunctionsStayBounded(t *testing.T) {
	line := ""
	for i := 0; i < 8; i++ {
		body := "x() { :; }; "
		for j := 0; j < 10; j++ {
			body += "f" + string(rune('1'+i)) + "; "
		}
		line += "f" + string(rune('0'+i)) + "() { " + body + "}; "
	}
	line += "f8() { git status; }; f0"
	if cmds := parseLine(line); len(cmds) > 2000 {
		t.Fatalf("%d commands: function expansion must stay bounded", len(cmds))
	}
}

// paws scan matches many lines on several goroutines at once; each still gets its own line's commands.
func TestMatchesFromSeveralGoroutines(t *testing.T) {
	commit := gitRule(t, "pre-commit")
	lines := map[string]bool{}
	for i := range 200 {
		lines[fmt.Sprintf("bash -c 'git commit -m %d'", i)] = true
		lines[fmt.Sprintf("bash -c 'git status %d'", i)] = false
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for line, want := range lines {
				if got := commit.Matches("Bash", line); got != want {
					t.Errorf("%q: matched %v, want %v", line, got, want)
				}
			}
		}()
	}
	wg.Wait()
}

// Each PowerShell block's text ends where the next block starts, so a long line of blocks costs time in its length.
func TestManyPowerShellBlocksStayFast(t *testing.T) {
	r := gitRule(t, "pre-push")
	for _, line := range []string{
		strings.Repeat("if ($x) { echo hi }; ", 5000),
		strings.Repeat("if ($x) { ", 5000) + strings.Repeat("}", 5000),
		strings.Repeat("$a | % { $_ } ", 7000),
		strings.Repeat("function f { if ($x) { echo } }; ", 4000),
		strings.Repeat("Write-Output (", 8000) + strings.Repeat(")", 8000),
	} {
		start := time.Now()
		if r.Matches("Bash", line) {
			t.Error("no git push here")
		}
		if d := time.Since(start); d > 5*time.Second && !raceOn {
			t.Errorf("%d bytes took %v", len(line), d)
		}
	}
}

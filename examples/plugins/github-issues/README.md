# GitHub issues to tasks

A trigger: every 15 minutes it looks at the open issues of a repository and proposes a task for each new one, the 50
newest at most. Baton files them held and tagged `#from-plugin`; nothing starts until you release a task.

Anyone can open an issue on a public repository, so read a task before you release it: its text is a stranger's.

Install it in Baton under Settings, Plugins, Git repository, with the folder `examples/plugins/github-issues`. Give it a
fine-grained token that may only read issues, allow it in a project and type that project's repository as `owner/name`.

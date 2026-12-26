# Security

Please report a vulnerability in private, with *Report a vulnerability* in the *Security* tab of the repository, and not in an issue. Say which version, and how to reproduce it. We confirm, fix, then publish.

What we most want to hear about: a way around `@auth`, an injection in SQL, a value or a token in a log, a request that stops the server.

[OPERATIONS.md](docs/OPERATIONS.md#secure) says how to deploy safely. `./check.sh full` looks for known vulnerabilities in the dependencies.

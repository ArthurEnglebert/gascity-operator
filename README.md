# gascity-operator

Un opérateur Kubernetes pour [Gas City](https://github.com/gastownhall/gascity). Trois objets du cluster : un **Dolt géré** (`DoltCluster`, une base et un compte par ville), un **parc de superviseurs** en répliques (`SupervisorPool`, sur lequel l'opérateur place les villes) et la **ville** (`City`). Un contrôleur prend à sa charge ce qui se fait aujourd'hui à la main : base et comptes, démarrage des superviseurs, sondes de santé, volumes, maire dans un pod à part et son réveil, reprise seule après la perte d'un nœud (derrière un bail), nettoyage des pods d'agents, mises à jour.

État : **conception proposée, révision 2** (aucun code). Le document est [`docs/design.md`](docs/design.md), en anglais : il est destiné à être proposé en amont avant d'être figé ; rien ici n'est stable. Plusieurs étapes dépendent de changements de `gc` (compte Dolt non `root`, volume persistant d'une session, étiquette de ville sur les pods), listés au §15.

## Règles

- Aucun secret, aucune adresse, aucun nom de machine dans le dépôt : il a vocation à être proposé en amont.
- Flux : ticket, branche, MR, fusion. `main` est protégée.

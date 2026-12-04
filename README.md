# gascity-operator

Un opérateur Kubernetes pour [Gas City](https://github.com/gastownhall/gascity) : une ville et ses agents décrits comme des objets du cluster, et un contrôleur qui prend à sa charge ce qui se fait aujourd'hui à la main (démarrage du superviseur, sondes de santé, réveil du maire, volumes, nettoyage des pods d'agents, mises à jour).

État : **conception proposée** (aucun code). Le document est [`docs/design.md`](docs/design.md), en anglais : il est destiné à être proposé en amont avant d'être figé ; rien ici n'est stable.

## Règles

- Aucun secret, aucune adresse, aucun nom de machine dans le dépôt : il a vocation à être proposé en amont.
- Flux : ticket, branche, MR, fusion. `main` est protégée.

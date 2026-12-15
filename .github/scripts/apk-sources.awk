# Prints the source package, version and aports commit of every package in an apk database.
/^o:/ { origin = substr($0, 3) }
/^V:/ { version = substr($0, 3) }
/^c:/ { commit = substr($0, 3) }
/^$/ { if (origin != "") print origin, version, commit; origin = version = commit = "" }
